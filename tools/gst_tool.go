package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"
)

// GSTLookupArgs is the input to the gst_lookup ADK tool.
type GSTLookupArgs struct {
	CompanyName string `json:"company_name"`
	GSTNumber   string `json:"gst_number"`
}

// GSTLookupResult is the output of the gst_lookup ADK tool. Confidence is
// "low" (including when GSTNumber is empty or no usable search result is
// found) or "high" when extraction found a clear match. PAN and State are
// derived deterministically from the GSTIN itself, not LLM-extracted —
// they're always accurate when the GSTIN is well-formed, regardless of
// whether the search/extraction below succeeds.
type GSTLookupResult struct {
	LegalName          string `json:"legal_name"`
	RegistrationStatus string `json:"registration_status"`
	Address            string `json:"address"`
	IncorporationDate  string `json:"incorporation_date"`
	Confidence         string `json:"confidence"`
	CompanyType        string `json:"company_type"` // e.g. Public/Private Limited, LLP
	CIN                string `json:"cin"`          // Corporate Identification Number
	Industry           string `json:"industry"`
	Turnover           string `json:"turnover"`       // revenue, as found (figure or range)
	EmployeeCount      string `json:"employee_count"` // headcount, as found (figure or range)
	Directors          string `json:"directors"`
	PAN                string `json:"pan"`   // derived from the GSTIN, not extracted
	State              string `json:"state"` // derived from the GSTIN, not extracted
}

// GSTUnavailable is the sentinel value used for any GST field that
// couldn't be found. Exported so callers formatting or filtering
// GSTLookupResult (e.g. workflow's merge node) share this one definition
// instead of duplicating the literal.
const GSTUnavailable = "data unavailable"

// GSTTool looks up GST-linked company data by searching public aggregators
// (Tofler, Zauba Corp, MCA) and having an LLM extract structured fields
// from the search snippets. There is no dedicated free GST verification
// API, so this is inherently best-effort — except PAN and State, which are
// derived directly from the GSTIN's own structure.
type GSTTool struct {
	search    *SearchTool
	extractor model.LLM
}

// NewGSTTool builds a GSTTool. extractor should be a fast/cheap model
// (e.g. gemini-2.5-flash-lite) since extraction is a small, frequent,
// low-stakes call.
func NewGSTTool(search *SearchTool, extractor model.LLM) *GSTTool {
	return &GSTTool{search: search, extractor: extractor}
}

// Tool wraps this GSTTool as an ADK tool.Tool.
func (g *GSTTool) Tool() (tool.Tool, error) {
	return functiontool.New(functiontool.Config{
		Name:        "gst_lookup",
		Description: "Look up GST-linked company details (legal name, registration status, address, company type, industry, turnover, employee count, directors) by GSTIN and company name. Best-effort: may return 'data unavailable'.",
	}, func(ctx agent.Context, args GSTLookupArgs) (GSTLookupResult, error) {
		return g.Lookup(ctx, args)
	})
}

// Lookup searches for the GSTIN/company name and extracts structured data
// from the results via LLM. It only returns an error for genuine
// infrastructure failures (the search call itself failing) — "no data
// found" and "extraction failed" both degrade to a low-confidence,
// "data unavailable" result instead of aborting the caller's turn. PAN and
// State are always set from the GSTIN itself, even when everything else
// fails.
func (g *GSTTool) Lookup(ctx context.Context, args GSTLookupArgs) (GSTLookupResult, error) {
	result := GSTLookupResult{
		Confidence:         "low",
		RegistrationStatus: GSTUnavailable,
		PAN:                panFromGSTIN(args.GSTNumber),
		State:              stateFromGSTIN(args.GSTNumber),
	}

	if strings.TrimSpace(args.GSTNumber) == "" {
		return result, nil
	}

	query := fmt.Sprintf("%s %s GST registration details", args.CompanyName, args.GSTNumber)
	results, err := g.search.Search(ctx, query)
	if err != nil {
		return result, fmt.Errorf("gst lookup %q: search: %w", args.GSTNumber, err)
	}
	if len(results) == 0 {
		return result, nil
	}

	extracted, err := g.extract(ctx, args, results)
	if err != nil {
		return result, nil
	}
	extracted.PAN = result.PAN
	extracted.State = result.State
	return extracted, nil
}

func (g *GSTTool) extract(ctx context.Context, args GSTLookupArgs, results []SearchResult) (GSTLookupResult, error) {
	var snippets strings.Builder
	for _, r := range results {
		fmt.Fprintf(&snippets, "- %s: %s (%s)\n", r.Title, r.Snippet, r.Link)
	}

	prompt := fmt.Sprintf(
		"Company: %s\nGSTIN: %s\n\nSearch results:\n%s\n"+
			"From these search results, extract as much of the following as you can find: "+
			"the company's legal name, GST registration status, registered address, incorporation date, "+
			"company type (e.g. Public Limited, Private Limited, LLP, Partnership), CIN (Corporate "+
			"Identification Number), industry/sector, turnover or revenue (as a figure or range, exactly "+
			"as stated), employee count (as a figure or range), and director names. "+
			"Reply with ONLY a JSON object with keys: legal_name, registration_status, address, "+
			"incorporation_date, company_type, cin, industry, turnover, employee_count, directors, "+
			"confidence (\"high\" or \"low\"). "+
			"If the results don't clearly match this company/GSTIN, set confidence to \"low\". "+
			"Use %q for any field you can't find — do not guess or invent values.",
		args.CompanyName, args.GSTNumber, snippets.String(), GSTUnavailable,
	)

	req := &model.LLMRequest{
		Contents: []*genai.Content{genai.NewContentFromText(prompt, genai.RoleUser)},
	}

	for resp, err := range g.extractor.GenerateContent(ctx, req, false) {
		if err != nil {
			return GSTLookupResult{}, err
		}
		if resp.Content == nil || len(resp.Content.Parts) == 0 {
			return GSTLookupResult{}, fmt.Errorf("gst extraction: empty response")
		}
		var result GSTLookupResult
		if err := json.Unmarshal([]byte(StripJSONFences(resp.Content.Parts[0].Text)), &result); err != nil {
			return GSTLookupResult{}, fmt.Errorf("gst extraction: parse JSON: %w", err)
		}
		return result, nil
	}
	return GSTLookupResult{}, fmt.Errorf("gst extraction: no response")
}

// StripJSONFences removes a markdown code fence an LLM might wrap its JSON
// reply in (e.g. "```json\n{...}\n```"). Gemini models do this noticeably
// more often than the Azure OpenAI models this system originally targeted,
// so every call site that parses a "reply with ONLY JSON"-instructed LLM
// response needs this, not just this package's own use.
func StripJSONFences(text string) string {
	text = strings.TrimSpace(text)
	text = strings.TrimPrefix(text, "```json")
	text = strings.TrimPrefix(text, "```")
	text = strings.TrimSuffix(text, "```")
	return strings.TrimSpace(text)
}

// panFromGSTIN extracts the PAN embedded in a well-formed GSTIN (its
// characters 3-12) — deterministic, not LLM-extracted, so it's always
// correct when the GSTIN itself is well-formed. Returns "" otherwise.
func panFromGSTIN(gstin string) string {
	gstin = strings.ToUpper(strings.TrimSpace(gstin))
	if len(gstin) != 15 {
		return ""
	}
	return gstin[2:12]
}

// gstStateCodes maps a GSTIN's first two digits to the issuing state/UT,
// per the official GST state code list. Codes 25 and 28 are retired
// (Daman & Diu merged into 26; Andhra Pradesh split into 36/37 in 2014).
var gstStateCodes = map[string]string{
	"01": "Jammu and Kashmir", "02": "Himachal Pradesh", "03": "Punjab",
	"04": "Chandigarh", "05": "Uttarakhand", "06": "Haryana", "07": "Delhi",
	"08": "Rajasthan", "09": "Uttar Pradesh", "10": "Bihar", "11": "Sikkim",
	"12": "Arunachal Pradesh", "13": "Nagaland", "14": "Manipur", "15": "Mizoram",
	"16": "Tripura", "17": "Meghalaya", "18": "Assam", "19": "West Bengal",
	"20": "Jharkhand", "21": "Odisha", "22": "Chhattisgarh", "23": "Madhya Pradesh",
	"24": "Gujarat", "26": "Dadra and Nagar Haveli and Daman and Diu",
	"27": "Maharashtra", "29": "Karnataka", "30": "Goa", "31": "Lakshadweep",
	"32": "Kerala", "33": "Tamil Nadu", "34": "Puducherry", "35": "Andaman and Nicobar Islands",
	"36": "Telangana", "37": "Andhra Pradesh", "38": "Ladakh",
}

// stateFromGSTIN derives the issuing state/UT from a GSTIN's first two
// digits — deterministic, not LLM-extracted. Returns "" if the prefix
// isn't a recognized code.
func stateFromGSTIN(gstin string) string {
	gstin = strings.TrimSpace(gstin)
	if len(gstin) < 2 {
		return ""
	}
	return gstStateCodes[gstin[:2]]
}
