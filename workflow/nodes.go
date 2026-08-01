package workflow

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"google.golang.org/adk/v2/agent"
	wf "google.golang.org/adk/v2/workflow"
	"google.golang.org/genai"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/yogprajapati/truelead-backend/models"
	"github.com/yogprajapati/truelead-backend/services"
	"github.com/yogprajapati/truelead-backend/tools"
)

// Session state keys, matching each agent's OutputKey in agents.go. Nodes
// not directly wired to an agent's output (i.e. persistNode) read these
// back via agent.Context.State() instead of a function argument, since
// ADK session state is shared across the whole graph run regardless of
// edges.
const (
	stateResearchOutput  = "research_output"
	stateFinancialOutput = "financial_output"
	stateReportBody      = "report_body"
)

var urlPattern = regexp.MustCompile(`https?://[^\s)\]]+`)

// NewMergeNode builds the node that assembles the JoinNode's fan-in map
// (keyed by predecessor node name — "research_agent"/"financial_agent",
// confirmed to match agent.Name() for AgentNode-wrapped agents) into the
// plain-text input the Report agent expects. Both agents reply with JSON;
// this parses that JSON into clean, labeled text rather than handing the
// Report agent raw JSON blobs to puzzle over.
func NewMergeNode() *wf.FunctionNode {
	return wf.NewFunctionNode("merge", func(ctx agent.Context, input map[string]any) (string, error) {
		research, _ := input["research_agent"].(string)
		financial, _ := input["financial_agent"].(string)
		return formatMergedSummary(parseResearchJSON(research), parseFinancialJSON(financial)), nil
	}, wf.NodeConfig{})
}

// formatMergedSummary builds the Report agent's input text from the
// parsed research/financial extractions, including only the fields that
// were actually found.
func formatMergedSummary(r researchExtraction, f tools.GSTLookupResult) string {
	var b strings.Builder

	b.WriteString("Research summary:\n")
	b.WriteString(r.Summary)
	b.WriteString("\n")
	writeField(&b, "Industry", string(r.Industry))
	writeField(&b, "Founded", string(r.FoundedYear))
	writeField(&b, "Employees", string(r.EmployeeRange))
	writeField(&b, "Products/Services", string(r.Products))
	writeField(&b, "Key People", string(r.KeyPeople))
	writeField(&b, "Headquarters", string(r.Headquarters))
	writeField(&b, "Recent News", string(r.RecentNews))

	b.WriteString("\nFinancial/GST summary:\n")
	writeField(&b, "Legal Name", f.LegalName)
	writeField(&b, "Registration Status", f.RegistrationStatus)
	writeField(&b, "Company Type", f.CompanyType)
	writeField(&b, "Address", f.Address)
	writeField(&b, "State", f.State)
	writeField(&b, "Incorporation Date", f.IncorporationDate)
	writeField(&b, "Turnover", f.Turnover)
	writeField(&b, "Employee Count", f.EmployeeCount)
	writeField(&b, "Industry", f.Industry)
	writeField(&b, "Directors", f.Directors)
	writeField(&b, "CIN", f.CIN)
	writeField(&b, "PAN", f.PAN)
	writeField(&b, "Data Confidence", f.Confidence)

	return b.String()
}

// writeField appends "label: value\n" only when value is non-empty and
// not the "data unavailable" sentinel, keeping the merged summary free of
// clutter the Report agent would otherwise have to filter out itself.
func writeField(b *strings.Builder, label, value string) {
	if value == "" || value == tools.GSTUnavailable {
		return
	}
	fmt.Fprintf(b, "%s: %s\n", label, value)
}

// companyProfileMarker is the literal prefix leadSeedPrompt (in
// enrichment_service.go) writes the company profile block with — must
// stay in sync with that function's own "Our Company: %s\n\n" format.
const companyProfileMarker = "Our Company: "

// NewRecommendationInputNode builds the node between the Report agent and
// the Recommendation agent. Without it, the Recommendation agent would
// only ever see the Report agent's raw output (a synthesis about the
// *prospect*, containing nothing about our own company) as its
// conversational input — graph edges pass a single predecessor's output
// forward, they don't make the original seed message visible to every
// downstream node the way session-state keys are. This was verified live:
// without this node, the Recommendation agent had zero real signal for
// "our company" and fabricated a plausible-sounding but entirely made-up
// company name in the email signature.
//
// ctx.UserContent() (documented as "UserContent that started this
// invocation") is available from any node's context regardless of graph
// position, which is what makes this fix possible without touching
// session-state plumbing at all — see NewParallelResearchFinancialNode's
// identical use of ctx.UserContent() for the same reason.
func NewRecommendationInputNode() *wf.FunctionNode {
	return wf.NewFunctionNode("recommendation_input", func(ctx agent.Context, reportBody string) (string, error) {
		profile := extractCompanyProfile(contentText(ctx.UserContent()))
		if profile == "" {
			return reportBody, nil
		}
		return fmt.Sprintf("%s%s\n\nProspect Report:\n%s", companyProfileMarker, profile, reportBody), nil
	}, wf.NodeConfig{})
}

// contentText concatenates every text part of a genai.Content — the seed
// message leadSeedPrompt builds is always a single text part, but this
// stays correct even if that ever changes.
func contentText(content *genai.Content) string {
	if content == nil {
		return ""
	}
	var b strings.Builder
	for _, part := range content.Parts {
		b.WriteString(part.Text)
	}
	return b.String()
}

// extractCompanyProfile pulls the company profile back out of the seed
// text leadSeedPrompt built, stopping at the blank line that separates it
// from the per-lead fields (Company Name/Website/etc.) that follow.
// Returns "" if the marker isn't present (e.g. the uploading user had no
// company profile text at all).
func extractCompanyProfile(seedText string) string {
	idx := strings.Index(seedText, companyProfileMarker)
	if idx == -1 {
		return ""
	}
	rest := seedText[idx+len(companyProfileMarker):]
	if end := strings.Index(rest, "\n\n"); end != -1 {
		return strings.TrimSpace(rest[:end])
	}
	return strings.TrimSpace(rest)
}

// NewPersistNode builds the terminal node: writes ResearchData,
// FinancialData, and a pending-review Report to Mongo, and marks the lead
// and its enrichment run accordingly.
func NewPersistNode(repo *services.MongoRepo) *wf.FunctionNode {
	return wf.NewFunctionNode("persist", func(ctx agent.Context, recommendationOutput string) (models.Report, error) {
		leadID, err := bson.ObjectIDFromHex(ctx.SessionID())
		if err != nil {
			return models.Report{}, fmt.Errorf("persist: invalid session/lead id %q: %w", ctx.SessionID(), err)
		}
		lead, err := repo.GetLeadByID(ctx, leadID)
		if err != nil {
			return models.Report{}, fmt.Errorf("persist: load lead %s: %w", leadID.Hex(), err)
		}

		now := time.Now().UTC()
		researchText := stateString(ctx, stateResearchOutput)
		financialText := stateString(ctx, stateFinancialOutput)
		reportText := stateString(ctx, stateReportBody)

		research := parseResearchData(leadID, now, researchText)
		if err := repo.UpsertResearchData(ctx, &research); err != nil {
			return models.Report{}, fmt.Errorf("persist: %w", err)
		}

		financial := parseFinancialData(leadID, now, financialText)
		if err := repo.UpsertFinancialData(ctx, &financial); err != nil {
			return models.Report{}, fmt.Errorf("persist: %w", err)
		}

		recommendations, emailDraft := splitRecommendationOutput(recommendationOutput)
		report := models.Report{
			LeadID:          leadID,
			BatchID:         lead.BatchID,
			GeneratedAt:     now,
			ReportBody:      reportText,
			Recommendations: recommendations,
			EmailDraft:      emailDraft,
			ReviewStatus:    models.ReviewStatusPendingReview,
		}
		if err := repo.InsertReport(ctx, &report); err != nil {
			return models.Report{}, fmt.Errorf("persist: %w", err)
		}

		if err := repo.UpdateLeadStatus(ctx, leadID, models.LeadStatusReported); err != nil {
			return models.Report{}, fmt.Errorf("persist: %w", err)
		}
		if err := repo.UpsertEnrichmentRun(ctx, &models.EnrichmentRun{
			LeadID:  leadID,
			BatchID: lead.BatchID,
			Stage:   models.StageAwaitingReview,
			Status:  models.RunStatusSucceeded,
		}); err != nil {
			return models.Report{}, fmt.Errorf("persist: %w", err)
		}

		return report, nil
	}, wf.NodeConfig{})
}

// stateString reads a session state key as a string, returning "" if the
// key is absent or not a string (e.g. the agent's turn produced no output
// due to an upstream failure) rather than erroring the whole persist step.
func stateString(ctx agent.Context, key string) string {
	v, err := ctx.State().Get(key)
	if err != nil {
		return ""
	}
	s, _ := v.(string)
	return s
}

// flexibleString unmarshals from either a JSON string or a JSON array of
// strings (joined with ", "). Tool-calling models are inconsistent about
// which shape they use for fields that could reasonably be either a
// single value or a list (e.g. "products", "key_people") — a plain
// `string` field fails json.Unmarshal for the *entire* surrounding object
// the moment the model picks the other shape, discarding every other
// field in the same reply. Accepting both is more robust than committing
// to one and hoping the model agrees.
type flexibleString string

func (f *flexibleString) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		*f = flexibleString(s)
		return nil
	}
	var list []string
	if err := json.Unmarshal(data, &list); err != nil {
		return err
	}
	*f = flexibleString(strings.Join(list, ", "))
	return nil
}

// researchExtraction is the JSON shape the Research agent is instructed to
// reply with (see NewResearchAgent in agents.go).
type researchExtraction struct {
	Summary       string         `json:"summary"`
	SourceURLs    []string       `json:"source_urls"`
	Industry      flexibleString `json:"industry"`
	FoundedYear   flexibleString `json:"founded_year"`
	EmployeeRange flexibleString `json:"employee_range"`
	Products      flexibleString `json:"products"`
	KeyPeople     flexibleString `json:"key_people"`
	Headquarters  flexibleString `json:"headquarters"`
	RecentNews    flexibleString `json:"recent_news"`
}

// parseResearchJSON decodes the Research agent's reply. If the model
// didn't comply with the instructed JSON format, this falls back to
// treating the whole reply as the summary and regex-extracting any URLs
// from it, rather than failing the whole run — research is best-effort.
func parseResearchJSON(text string) researchExtraction {
	var ext researchExtraction
	if err := json.Unmarshal([]byte(tools.StripJSONFences(text)), &ext); err != nil {
		return researchExtraction{Summary: text, SourceURLs: urlPattern.FindAllString(text, -1)}
	}
	if ext.Summary == "" {
		ext.Summary = text
	}
	if len(ext.SourceURLs) == 0 {
		ext.SourceURLs = urlPattern.FindAllString(text, -1)
	}
	return ext
}

// parseFinancialJSON decodes the Financial agent's reply, which is
// instructed to be the gst_lookup tool's raw JSON. Returns the zero value
// if the model didn't comply (paraphrased instead of echoing verbatim) —
// callers fall back to the raw text for Summary/display.
func parseFinancialJSON(text string) tools.GSTLookupResult {
	var result tools.GSTLookupResult
	_ = json.Unmarshal([]byte(tools.StripJSONFences(text)), &result)
	return result
}

// parseResearchData builds the full ResearchData record from the Research
// agent's raw reply.
func parseResearchData(leadID bson.ObjectID, generatedAt time.Time, researchText string) models.ResearchData {
	ext := parseResearchJSON(researchText)
	return models.ResearchData{
		LeadID:        leadID,
		GeneratedAt:   generatedAt,
		Summary:       ext.Summary,
		SourceURLs:    ext.SourceURLs,
		Industry:      string(ext.Industry),
		FoundedYear:   string(ext.FoundedYear),
		EmployeeRange: string(ext.EmployeeRange),
		Products:      string(ext.Products),
		KeyPeople:     string(ext.KeyPeople),
		Headquarters:  string(ext.Headquarters),
		RecentNews:    string(ext.RecentNews),
	}
}

// parseFinancialData builds the full FinancialData record from the
// Financial agent's raw reply. Summary always retains the raw text
// regardless of whether JSON parsing succeeded, since gst_tool's own
// Summary-equivalent field doesn't exist on GSTLookupResult — the caller
// needs the original text for display/debugging either way.
func parseFinancialData(leadID bson.ObjectID, generatedAt time.Time, financialText string) models.FinancialData {
	result := parseFinancialJSON(financialText)
	return models.FinancialData{
		LeadID:             leadID,
		GeneratedAt:        generatedAt,
		Summary:            financialText,
		LegalName:          result.LegalName,
		RegistrationStatus: result.RegistrationStatus,
		Address:            result.Address,
		IncorporationDate:  result.IncorporationDate,
		Confidence:         result.Confidence,
		CompanyType:        result.CompanyType,
		PAN:                result.PAN,
		CIN:                result.CIN,
		State:              result.State,
		Industry:           result.Industry,
		Turnover:           result.Turnover,
		EmployeeCount:      result.EmployeeCount,
		Directors:          result.Directors,
	}
}

// splitRecommendationOutput separates the recommendation agent's reply
// into its recommendations and email-draft sections using the delimiter
// specified in its instruction (see RecommendationSectionMarker in
// agents.go). If the model didn't follow the format, the whole reply is
// kept as Recommendations and EmailDraft is left empty rather than
// guessing at a split.
func splitRecommendationOutput(text string) (recommendations, emailDraft string) {
	idx := strings.Index(text, RecommendationSectionMarker)
	if idx == -1 {
		return strings.TrimSpace(text), ""
	}
	before := strings.TrimSpace(text[:idx])
	before = strings.TrimPrefix(before, "RECOMMENDATIONS:")
	after := strings.TrimSpace(text[idx+len(RecommendationSectionMarker):])
	return strings.TrimSpace(before), after
}
