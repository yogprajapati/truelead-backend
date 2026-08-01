// Package scraper fetches a lead's own website directly, as a data source
// distinct from the search tool (which finds third-party mentions).
package scraper

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/gocolly/colly/v2"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"

	"github.com/yogprajapati/truelead-backend/config"
)

const maxPageTextChars = 2000

// candidatePaths are checked in addition to the site root. A missing page
// on any of these is expected and not an error — most sites don't have all
// of them.
var candidatePaths = []string{"/about", "/about-us", "/contact"}

// ScrapeArgs is the input to the scrape_company_site ADK tool. The JSON
// tag is "website" (not "website_url") because tool-calling models
// consistently guessed that name regardless of the schema's actual
// declared property name, causing every call to fail ADK's strict
// argument validation — matching the model's natural expectation instead
// of fighting it.
type ScrapeArgs struct {
	WebsiteURL string `json:"website"`
}

// ScrapeResult is the output of the scrape_company_site ADK tool.
type ScrapeResult struct {
	Title           string `json:"title"`
	MetaDescription string `json:"meta_description"`
	AboutText       string `json:"about_text"`
	ContactText     string `json:"contact_text"`
}

// Scraper fetches a lead's own website via Colly. It never follows
// discovered links off the target domain — this is a single-site fetch of
// known candidate pages, not a crawl.
type Scraper struct {
	cfg config.Scraper
}

// NewScraper builds a Scraper.
func NewScraper(cfg config.Scraper) *Scraper {
	return &Scraper{cfg: cfg}
}

// Tool wraps this Scraper as an ADK tool.Tool.
func (s *Scraper) Tool() (tool.Tool, error) {
	return functiontool.New(functiontool.Config{
		Name:        "scrape_company_site",
		Description: "Fetch a company's own website (root, about, contact pages) and return its title, meta description, and page text.",
	}, func(ctx agent.Context, args ScrapeArgs) (ScrapeResult, error) {
		return s.ScrapeCompanySite(ctx, args)
	})
}

// ScrapeCompanySite fetches the root page plus a fixed set of candidate
// pages (about/contact) from the lead's own website. An empty WebsiteURL
// returns an empty result, not an error — not every lead has a website.
func (s *Scraper) ScrapeCompanySite(ctx context.Context, args ScrapeArgs) (ScrapeResult, error) {
	if strings.TrimSpace(args.WebsiteURL) == "" {
		return ScrapeResult{}, nil
	}

	parsed, err := normalizeWebsiteURL(args.WebsiteURL)
	if err != nil {
		return ScrapeResult{}, fmt.Errorf("scrape %q: %w", args.WebsiteURL, err)
	}

	var result ScrapeResult
	var pageTexts []string

	// AllowedDomains must be the bare hostname, without port — Colly
	// compares it against the request's hostname stripped of port, so
	// passing parsed.Host (which includes a port, if any) would always
	// mismatch and reject every request as a "Forbidden domain".
	c := colly.NewCollector(colly.AllowedDomains(parsed.Hostname()))
	c.Context = ctx
	c.SetRequestTimeout(s.cfg.RequestTimeout)
	if s.cfg.UserAgent != "" {
		c.UserAgent = s.cfg.UserAgent
	}
	_ = c.Limit(&colly.LimitRule{DomainGlob: "*", Delay: s.cfg.RequestDelay, Parallelism: 1})

	c.OnHTML("title", func(e *colly.HTMLElement) {
		if result.Title == "" {
			result.Title = strings.TrimSpace(e.Text)
		}
	})
	c.OnHTML(`meta[name="description"]`, func(e *colly.HTMLElement) {
		if result.MetaDescription == "" {
			result.MetaDescription = strings.TrimSpace(e.Attr("content"))
		}
	})
	c.OnHTML("body", func(e *colly.HTMLElement) {
		pageTexts = append(pageTexts, truncate(strings.TrimSpace(e.Text), maxPageTextChars))
	})

	root := parsed.Scheme + "://" + parsed.Host
	if err := c.Visit(root); err != nil {
		return ScrapeResult{}, fmt.Errorf("scrape %q: %w", root, err)
	}
	rootText := ""
	if len(pageTexts) > 0 {
		rootText = pageTexts[len(pageTexts)-1]
	}

	for _, p := range candidatePaths {
		pageTexts = pageTexts[:0]
		if err := c.Visit(root + p); err != nil {
			continue // missing page is expected, not an error
		}
		if len(pageTexts) == 0 {
			continue
		}
		text := pageTexts[len(pageTexts)-1]
		if text == rootText {
			// Some sites (SPAs, generic catch-all templates) return the
			// same content for every path instead of a real 404. Identical
			// text to the root page means this isn't a genuine distinct
			// about/contact page, so don't attribute it as one.
			continue
		}
		switch {
		case strings.Contains(p, "contact"):
			result.ContactText = text
		case result.AboutText == "":
			// First matching about-like page wins (e.g. prefer /about
			// over /about-us if both exist), rather than the last one
			// visited.
			result.AboutText = text
		}
	}
	if result.AboutText == "" {
		result.AboutText = rootText
	}

	return result, nil
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}

// normalizeWebsiteURL parses a lead's website value, defaulting to https
// when no scheme is given. Bare domains like "example.com" (a common way
// to enter a website in a spreadsheet) otherwise parse with an empty Host,
// since url.Parse treats a schemeless string as an opaque path.
func normalizeWebsiteURL(raw string) (*url.URL, error) {
	parsed, err := url.Parse(raw)
	if err == nil && parsed.Scheme == "" {
		parsed, err = url.Parse("https://" + raw)
	}
	if err != nil || parsed.Host == "" {
		return nil, fmt.Errorf("invalid URL")
	}
	return parsed, nil
}
