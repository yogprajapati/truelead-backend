// Package tools provides ADK-compatible tools (search, GST lookup) shared
// across the research and financial agents.
package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"

	"github.com/yogprajapati/truelead-backend/config"
	"github.com/yogprajapati/truelead-backend/models"
	"github.com/yogprajapati/truelead-backend/services"
)

// SearchResult is one organic result from a SerpApi Google search.
type SearchResult struct {
	Position int    `json:"position"`
	Title    string `json:"title"`
	Link     string `json:"link"`
	Snippet  string `json:"snippet"`
}

type serpApiResponse struct {
	OrganicResults []SearchResult `json:"organic_results"`
}

// SearchTool wraps SerpApi web search with a Mongo-backed cache, so repeat
// lookups for the same query (common across leads sharing a GST aggregator
// page, or reprocessed leads) don't pay for another paid API call.
type SearchTool struct {
	httpClient *http.Client
	apiKey     string
	repo       *services.MongoRepo
}

// NewSearchTool builds a SearchTool. Fails fast if the SerpApi key is empty.
func NewSearchTool(cfg config.SerpApi, repo *services.MongoRepo) (*SearchTool, error) {
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("search tool: SerpApi API key is required")
	}
	return &SearchTool{
		httpClient: &http.Client{Timeout: 15 * time.Second},
		apiKey:     cfg.APIKey,
		repo:       repo,
	}, nil
}

// SearchArgs is the input to the web_search ADK tool.
type SearchArgs struct {
	Query string `json:"query"`
}

// SearchResults is the output of the web_search ADK tool.
type SearchResults struct {
	Results []SearchResult `json:"results"`
}

// Tool wraps this SearchTool as an ADK tool.Tool, callable by an LLM agent.
func (s *SearchTool) Tool() (tool.Tool, error) {
	return functiontool.New(functiontool.Config{
		Name:        "web_search",
		Description: "Search the public web via Google for a company, GSTIN, or topic. Returns titles, links, and snippets.",
	}, func(ctx agent.Context, args SearchArgs) (SearchResults, error) {
		results, err := s.Search(ctx, args.Query)
		if err != nil {
			return SearchResults{}, err
		}
		return SearchResults{Results: results}, nil
	})
}

// Search runs a SerpApi Google search, serving from the Mongo cache when
// available. Cache reads/writes are best-effort: a cache failure falls
// through to a live search rather than failing the whole call. Uses
// SerpApi's own default result count (~10) — see SearchN for callers that
// need more results from a single call.
func (s *SearchTool) Search(ctx context.Context, query string) ([]SearchResult, error) {
	return s.search(ctx, query, 0)
}

// SearchN behaves like Search but requests up to num organic results
// (SerpApi's "num" parameter) instead of the default ~10. Used by the
// company-lookup pipeline (workflow/company_lookup.go), which deliberately
// issues one broadened, higher-result-count call instead of several
// separate searches — see that file's doc comment for the reasoning.
// Cached separately from Search(query) for the same query, since they are
// genuinely different SerpApi requests with different result sets.
func (s *SearchTool) SearchN(ctx context.Context, query string, num int) ([]SearchResult, error) {
	return s.search(ctx, query, num)
}

// search is Search/SearchN's shared cache-then-live implementation. num
// <= 0 means "use SerpApi's own default," matching Search's historical
// behavior and its cache key exactly, so existing cached entries stay valid.
func (s *SearchTool) search(ctx context.Context, query string, num int) ([]SearchResult, error) {
	key := cacheKey(query, num)

	if cached, err := s.repo.GetCachedSearch(ctx, key); err == nil && cached != nil {
		var results []SearchResult
		if jsonErr := json.Unmarshal(cached.ResultsJSON, &results); jsonErr == nil {
			return results, nil
		}
	}

	results, err := s.liveSearch(ctx, query, num)
	if err != nil {
		return nil, err
	}

	if resultsJSON, jsonErr := json.Marshal(results); jsonErr == nil {
		_ = s.repo.PutCachedSearch(ctx, &models.SearchCache{
			ID:          key,
			Query:       query,
			ResultsJSON: resultsJSON,
			CachedAt:    time.Now().UTC(),
		})
	}

	return results, nil
}

func (s *SearchTool) liveSearch(ctx context.Context, query string, num int) ([]SearchResult, error) {
	values := url.Values{
		"engine":  {"google"},
		"q":       {query},
		"api_key": {s.apiKey},
	}
	if num > 0 {
		values.Set("num", fmt.Sprintf("%d", num))
	}
	reqURL := "https://serpapi.com/search?" + values.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, fmt.Errorf("search %q: build request: %w", query, err)
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("search %q: request: %w", query, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("search %q: serpapi returned status %d", query, resp.StatusCode)
	}

	var parsed serpApiResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return nil, fmt.Errorf("search %q: decode response: %w", query, err)
	}
	return parsed.OrganicResults, nil
}

// cacheKey incorporates num so a higher-count search (SearchN) is cached
// independently from a default-count search (Search) for the same query
// text — reusing a 10-result cache entry to answer a 20-result request
// would silently under-deliver. num <= 0 hashes exactly like the original
// single-argument cacheKey(query) did, so every entry already sitting in
// search_cache from before SearchN existed stays valid instead of being
// silently orphaned by a key-format change.
func cacheKey(query string, num int) string {
	normalized := strings.ToLower(strings.TrimSpace(query))
	if num > 0 {
		normalized = fmt.Sprintf("%s|%d", normalized, num)
	}
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:])
}
