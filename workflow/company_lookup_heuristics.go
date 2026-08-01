package workflow

import (
	"fmt"
	"strings"

	"github.com/yogprajapati/truelead-backend/tools"
)

// lookupHeuristics is simple, deterministic best-guess extraction over raw
// SerpApi organic results — no LLM involved — so the structuring agent
// gets a head start instead of having to infer everything from snippet
// prose alone.
type lookupHeuristics struct {
	GuessedWebsite string
	LinkedInURL    string
	FacebookURL    string
}

// nonCompanyDomains are domains that show up constantly in company
// searches but are never themselves the company's own website — skipped
// when guessing GuessedWebsite so a Wikipedia/LinkedIn/Crunchbase page
// doesn't get mistaken for the company's own site.
var nonCompanyDomains = []string{
	"linkedin.com", "facebook.com", "twitter.com", "x.com", "instagram.com",
	"wikipedia.org", "crunchbase.com", "youtube.com", "glassdoor.com",
	"indeed.com", "bloomberg.com",
}

func extractLookupHeuristics(results []tools.SearchResult) lookupHeuristics {
	var h lookupHeuristics
	for _, r := range results {
		link := strings.ToLower(r.Link)
		if h.LinkedInURL == "" && strings.Contains(link, "linkedin.com/company/") {
			h.LinkedInURL = r.Link
			continue
		}
		if h.FacebookURL == "" && strings.Contains(link, "facebook.com/") {
			h.FacebookURL = r.Link
			continue
		}
		if h.GuessedWebsite == "" && !isNonCompanyDomain(link) {
			h.GuessedWebsite = r.Link
		}
	}
	return h
}

func isNonCompanyDomain(link string) bool {
	for _, d := range nonCompanyDomains {
		if strings.Contains(link, d) {
			return true
		}
	}
	return false
}

// formatSnippets renders search results as the plain-text block both
// company-lookup agents read as part of their input — numbered so the
// verification agent's instruction ("reconcile against the snippets") has
// something concrete to reference.
func formatSnippets(results []tools.SearchResult) string {
	if len(results) == 0 {
		return "(no search results found)"
	}
	var b strings.Builder
	for i, r := range results {
		fmt.Fprintf(&b, "%d. %s\n   %s\n   %s\n\n", i+1, r.Title, r.Link, r.Snippet)
	}
	return b.String()
}
