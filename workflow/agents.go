// Package workflow builds the ADK agents and (in a later increment) the
// graph that orchestrates them.
package workflow

import (
	"fmt"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool"
)

// NewResearchAgent builds Agent 1: researches a lead's public presence
// using its own website (via the scrape tool) and third-party mentions
// (via the search tool). No OutputSchema — this agent must remain free to
// make tool calls, and ADK disallows OutputSchema together with tools;
// structured output is instead enforced the same way as the Financial
// Agent's tool result: instructing a JSON-only final reply, parsed in
// workflow/nodes.go with a graceful fallback to raw text if the model
// doesn't comply.
func NewResearchAgent(m model.LLM, search, scrape tool.Tool) (agent.Agent, error) {
	return llmagent.New(llmagent.Config{
		Name:        "research_agent",
		Description: "Researches a company's public presence and news.",
		Model:       m,
		Tools:       []tool.Tool{search, scrape},
		Mode:        llmagent.ModeSingleTurn,
		OutputKey:   "research_output",
		Instruction: "Research the given company using scrape_company_site on its own website " +
			"and web_search for third-party mentions and news. Once you have gathered enough " +
			"information, reply with ONLY a JSON object (no other text) with keys: " +
			"summary (a 3-5 sentence overview), source_urls (array of URLs you actually used), " +
			"industry, founded_year, employee_range, products (products/services offered), " +
			"key_people (founders/leadership mentioned), headquarters (city/location), and " +
			"recent_news (notable recent developments). Use an empty string (or empty array for " +
			"source_urls) for anything you couldn't find — do not guess or invent values.",
	})
}

// NewFinancialAgent builds Agent 2: looks up GST-linked company data via
// the gst_lookup tool and relays its structured result.
//
// The instruction is unusually explicit about *how* to call the tool
// because live testing caught the model calling gst_lookup with empty
// arguments ({}) instead of the given company name/GSTIN — ADK's
// validator rejects the call, and on the follow-up turn the model has
// sometimes replied with a plain "please provide the company name and
// GST number" instead of retrying with the values it was already given.
// That reply is valid, error-free text (finish_reason "stop"), so it
// doesn't trigger node-level retry — the fix has to be making the first
// call correct, not hoping a retry cleans it up.
func NewFinancialAgent(m model.LLM, gstLookup tool.Tool) (agent.Agent, error) {
	return llmagent.New(llmagent.Config{
		Name:        "financial_agent",
		Description: "Looks up a company's GST registration and financial standing.",
		Model:       m,
		Tools:       []tool.Tool{gstLookup},
		Mode:        llmagent.ModeSingleTurn,
		OutputKey:   "financial_output",
		Instruction: "You are given a company name and a GST number below. Call gst_lookup " +
			"exactly once, passing company_name and gst_number set to those EXACT values from " +
			"the message below — never call it with empty or placeholder arguments. " +
			"Then reply with ONLY the tool's JSON result, unchanged. Do not add commentary, " +
			"and never ask the user for the company name or GST number — they are already " +
			"provided below.",
	})
}

// NewReportAgent builds Agent 3: synthesizes the research and financial
// summaries (supplied as this node's input, not session-state templating)
// into one prospect report. No tools — pure synthesis.
func NewReportAgent(m model.LLM) (agent.Agent, error) {
	return llmagent.New(llmagent.Config{
		Name:        "report_agent",
		Description: "Writes a combined prospect report from research and financial findings.",
		Model:       m,
		Mode:        llmagent.ModeSingleTurn,
		OutputKey:   "report_body",
		Instruction: "You will be given a research summary and a financial/GST summary for " +
			"a company. Write a concise prospect report for a sales team: company overview, " +
			"GST standing, and key facts worth knowing before an outreach call.",
	})
}

// RecommendationSectionMarker is the literal delimiter the recommendation
// agent is instructed to reply with, separating its two sections. Parsing
// this (see workflow/nodes.go) is far more reliable than trying to infer
// the split from free-form text, and simpler than wiring structured
// OutputSchema support through the Azure model adapter, which doesn't yet
// pass response-format hints down to the underlying API — a fast-follow if
// this delimiter approach ever proves unreliable in practice.
const RecommendationSectionMarker = "EMAIL:"

// NewRecommendationAgent builds Agent 4: given the Agent 3 report and our
// own company's line of business, produces outreach recommendations and a
// personalized email draft. Unlike the original single-tenant version,
// "our company" is no longer a fixed startup-time constant — it now
// varies per batch (the uploading user's own CompanyOverview/Sector), so
// the instruction instead tells the model to read it from the seed
// message at the start of the conversation (see
// EnrichmentService.leadSeedPrompt), which ADK's session state keeps
// visible to every downstream node in the same run.
func NewRecommendationAgent(m model.LLM) (agent.Agent, error) {
	return llmagent.New(llmagent.Config{
		Name:        "recommendation_agent",
		Description: "Drafts business recommendations and a personalized outreach email.",
		Model:       m,
		Mode:        llmagent.ModeSingleTurn,
		OutputKey:   "recommendation_output",
		Instruction: fmt.Sprintf(
			"The conversation's first message begins with an \"Our Company\" block describing "+
				"our own company's line of business — that block's text names our actual company "+
				"(e.g. \"Acme Analytics builds...\" means the company's real name is \"Acme "+
				"Analytics\"). Identify that real name from the description and use it throughout, "+
				"including in the signature below — never write the literal phrase \"our company\" "+
				"or \"Our Company\" as if it were the name itself, and never use a generic "+
				"placeholder. You will also be given a prospect report for another company. "+
				"Reply in EXACTLY this format, with no other text:\n\n"+
				"RECOMMENDATIONS:\n<2-3 bullet points on how our company could help theirs>\n\n"+
				"%s\n"+
				"Subject: <a specific, non-generic subject line naming the prospect's company or "+
				"situation — never \"Introduction\", \"Partnership Opportunity\", or similar filler>\n\n"+
				"<the email body, written as a real salesperson would send it, following this shape:>\n"+
				"1. Opening hook (1-2 sentences) that references something concrete and specific "+
				"from the prospect report above — their actual industry, a real detail from their "+
				"research summary, or their GST/registration standing. Never open with \"I hope this "+
				"email finds you well\", \"I came across your company\", or any other generic opener.\n"+
				"2. A clear value statement (1-2 sentences) connecting a specific thing our company "+
				"does to a specific need or gap implied by the prospect report — not a generic list "+
				"of our services.\n"+
				"3. A single, low-friction call to action (one sentence) — a short call or reply, "+
				"not a vague \"let me know if you're interested\".\n"+
				"4. A professional signature block on its own lines: a plausible sender name and "+
				"title, then our company's real name as identified above (never the literal \"our company\").\n"+
				"Write in plain, confident, human business prose — vary sentence length, avoid "+
				"corporate cliches (\"synergy\", \"leverage\", \"circle back\", \"touch base\"), and "+
				"never mention that this email was generated or drafted by an AI.",
			RecommendationSectionMarker,
		),
	})
}
