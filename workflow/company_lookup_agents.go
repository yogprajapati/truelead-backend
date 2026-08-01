package workflow

import (
	"fmt"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool"
)

// lookupResponseShape is the literal JSON shape both company-lookup agents
// are instructed to reply with — a subset of models.FirmographicLookupDoc's
// fields (only what an LLM can actually determine; UserID/LookupCount/etc.
// are stamped on afterward by CompanyLookupService, never asked of the model).
const lookupResponseShape = `{
  "company_name": "<official company name>",
  "website": "<official website URL, or \"\" if unknown>",
  "logo_url": "<a URL to the company's logo if one appeared in the sources, else \"\">",
  "contact_person": "<a named contact/executive if found, else \"\">",
  "contact_details": "<an email/phone if found, else \"\">",
  "location": "<headquarters city/country if found, else \"\">",
  "business_model": "<exactly one of: product, service, hybrid>",
  "products": [{"name": "...", "description": "<multi-sentence: what it is, how it works/core functionality, key features, who it's for>"}],
  "services": [{"name": "...", "description": "<multi-sentence: what it is, how it's delivered/how it works, key features, who it's for>"}]
}`

// catalogDetailInstruction is shared by both agents — the "list everything,
// describe it properly" rule that applies identically whether an item is
// first extracted (structuring) or reconciled (verification), so the two
// passes can't silently disagree on how thorough a catalog entry should be.
const catalogDetailInstruction = "For products and services: include every distinct one the " +
	"snippets actually mention — don't stop at just one or two if more are named. For each " +
	"item's description, write several sentences covering what it is, how it works or how it's " +
	"delivered, its key features, and who it's for — never a single generic line like \"a " +
	"software product by the company.\" Base all of this strictly on what the snippets say about " +
	"that item; if the snippets only give a short mention, write a short-but-complete description " +
	"rather than padding it with invented specifics."

// NewFirmographicStructuringAgent builds the first company-lookup pass:
// given raw search snippets as plain input text (no tool access — it
// works only from what it's given, it doesn't search on its own), extract
// a structured firmographic profile. Uses the mini model, matching the
// tier Research/Financial Agents already use for tool-free/tool-calling
// extraction work.
func NewFirmographicStructuringAgent(m model.LLM) (agent.Agent, error) {
	return llmagent.New(llmagent.Config{
		Name:        "lookup_structuring_agent",
		Description: "Extracts a structured firmographic profile from search result snippets.",
		Model:       m,
		Mode:        llmagent.ModeSingleTurn,
		OutputKey:   "lookup_structuring_output",
		Instruction: fmt.Sprintf(
			"You will be given a company name/search query, followed by a list of web search "+
				"result snippets about it. Extract everything you can determine ONLY from those "+
				"snippets — never invent or assume a specific fact (a named contact, an exact "+
				"product, a website URL, a location) that isn't actually present in them. "+
				"Classify business_model as \"product\" if the company primarily sells "+
				"manufactured/software products, \"service\" if it primarily sells services/"+
				"consulting/labor, or \"hybrid\" if the snippets clearly describe both.\n\n"+
				"%s\n\n"+
				"If the snippets are marked \"(no search results found)\" or otherwise give you "+
				"nothing to work with, the search itself failed — in that case, and ONLY in that "+
				"case, you may fall back on your own general knowledge for company_name and "+
				"business_model if this is a company you are highly confident you already know "+
				"(e.g. a well-known global company), instead of leaving them blank. Still leave "+
				"website/logo_url/contact_person/contact_details/location/products/services empty "+
				"in that fallback case rather than guessing specific details you can't verify.\n\n"+
				"Reply with ONLY this JSON shape, no other text:\n%s",
			catalogDetailInstruction, lookupResponseShape,
		),
	})
}

// NewLookupVerificationAgent builds the second company-lookup pass: given
// the structuring agent's output plus the same raw snippets, reconcile
// and produce the final, authoritative record. It has the web_search tool
// available, but is explicitly instructed to treat it as a fallback for
// gaps, not a routine re-check — the pipeline already issued one
// deliberately broadened search (see CompanyLookupService.Lookup); a
// second call here should be the exception, not the rule. Uses gpt-4o,
// matching the tier Report/Recommendation Agents already use for final
// synthesis.
func NewLookupVerificationAgent(m model.LLM, webSearch tool.Tool) (agent.Agent, error) {
	return llmagent.New(llmagent.Config{
		Name:        "lookup_verification_agent",
		Description: "Cross-checks and finalizes a company's firmographic profile.",
		Model:       m,
		Tools:       []tool.Tool{webSearch},
		Mode:        llmagent.ModeSingleTurn,
		OutputKey:   "lookup_verification_output",
		Instruction: fmt.Sprintf(
			"You will be given a draft structured firmographic profile (as JSON) and the original "+
				"search snippets it was built from. Review the draft against those snippets: fix any "+
				"field that's inconsistent with what the snippets actually say, and fill in a field "+
				"only if the snippets support it.\n\n"+
				"%s Don't compress the draft's product/service descriptions down to a single line "+
				"if the snippets support more detail than that — preserve or improve their "+
				"thoroughness, never shorten them for the sake of brevity.\n\n"+
				"If the snippets are marked \"(no search results found)\", the search itself failed — "+
				"the draft's company_name/business_model may already be a deliberate, flagged "+
				"best-effort guess from general knowledge in that case; leave them as-is rather than "+
				"blanking them out just because the (empty) snippets don't support them. Still don't "+
				"add any new specific detail (a contact, a product, a location) that isn't grounded "+
				"in the snippets or a fallback search you actually performed.\n\n"+
				"Only call web_search if a required field (company_name or business_model) is still "+
				"missing or clearly wrong after reviewing the snippets — this is a fallback for gaps, "+
				"not a routine re-check; if the draft is already well-supported by the given "+
				"snippets, do not search again.\n\n"+
				"Never invent a fact that isn't supported by the snippets or a fallback search you "+
				"actually performed. Reply with ONLY this final JSON shape, no other text:\n%s",
			catalogDetailInstruction, lookupResponseShape,
		),
	})
}
