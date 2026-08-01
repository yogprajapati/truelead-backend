package scraper

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/yogprajapati/truelead-backend/config"
)

func TestNormalizeWebsiteURL(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		wantErr bool
		host    string
	}{
		{"bare domain defaults to https", "example.com", false, "example.com"},
		{"www bare domain", "www.example.com", false, "www.example.com"},
		{"explicit https", "https://example.com", false, "example.com"},
		{"explicit http", "http://example.com/path", false, "example.com"},
		{"empty string is invalid", "", true, ""},
		{"garbage is invalid", "not a url at all $$$", true, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u, err := normalizeWebsiteURL(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q, got none (host=%q)", tc.raw, u.Host)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.raw, err)
			}
			if u.Host != tc.host {
				t.Fatalf("raw=%q: got host %q, want %q", tc.raw, u.Host, tc.host)
			}
		})
	}
}

func TestScrapeCompanySite(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<html><head><title>Root Title</title>
			<meta name="description" content="Root description"></head>
			<body>Root body text</body></html>`))
	})
	mux.HandleFunc("/about", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<html><body>About page text</body></html>`))
	})
	mux.HandleFunc("/about-us", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<html><body>About-us page text (should NOT win over /about)</body></html>`))
	})
	mux.HandleFunc("/contact", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<html><body>Contact page text</body></html>`))
	})
	// no handler for anything else -> ServeMux returns 404

	server := httptest.NewServer(mux)
	defer server.Close()

	s := NewScraper(config.Scraper{
		RequestTimeout: 5 * time.Second,
		UserAgent:      "test-agent",
		RequestDelay:   0,
	})

	result, err := s.ScrapeCompanySite(context.Background(), ScrapeArgs{WebsiteURL: server.URL})
	if err != nil {
		t.Fatalf("ScrapeCompanySite: %v", err)
	}

	if result.Title != "Root Title" {
		t.Errorf("Title = %q, want %q", result.Title, "Root Title")
	}
	if result.MetaDescription != "Root description" {
		t.Errorf("MetaDescription = %q, want %q", result.MetaDescription, "Root description")
	}
	if result.AboutText != "About page text" {
		t.Errorf("AboutText = %q, want %q (first match /about should win over /about-us)", result.AboutText, "About page text")
	}
	if result.ContactText != "Contact page text" {
		t.Errorf("ContactText = %q, want %q", result.ContactText, "Contact page text")
	}
}

func TestScrapeCompanySite_EmptyWebsite(t *testing.T) {
	s := NewScraper(config.Scraper{RequestTimeout: 5 * time.Second})
	result, err := s.ScrapeCompanySite(context.Background(), ScrapeArgs{WebsiteURL: ""})
	if err != nil {
		t.Fatalf("expected no error for empty website, got: %v", err)
	}
	if result != (ScrapeResult{}) {
		t.Fatalf("expected empty result, got: %+v", result)
	}
}

func TestScrapeCompanySite_CatchAllServerIgnored(t *testing.T) {
	// Some sites (SPAs, generic templates) return HTTP 200 with identical
	// content for every path instead of a real 404. The scraper should not
	// mistake that for genuine distinct about/contact pages.
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<html><head><title>SPA</title></head><body>Same content everywhere</body></html>`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	s := NewScraper(config.Scraper{RequestTimeout: 5 * time.Second})
	result, err := s.ScrapeCompanySite(context.Background(), ScrapeArgs{WebsiteURL: server.URL})
	if err != nil {
		t.Fatalf("ScrapeCompanySite: %v", err)
	}
	if result.AboutText != "Same content everywhere" {
		t.Errorf("AboutText = %q, want fallback to root text", result.AboutText)
	}
	if result.ContactText != "" {
		t.Errorf("ContactText = %q, want empty (catch-all /contact should be ignored as a duplicate of root)", result.ContactText)
	}
}

func TestScrapeCompanySite_NoAboutOrContactPage(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`<html><head><title>Only Root</title></head><body>Only root body</body></html>`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	s := NewScraper(config.Scraper{RequestTimeout: 5 * time.Second})
	result, err := s.ScrapeCompanySite(context.Background(), ScrapeArgs{WebsiteURL: server.URL})
	if err != nil {
		t.Fatalf("ScrapeCompanySite: %v", err)
	}
	if result.AboutText != "Only root body" {
		t.Errorf("AboutText = %q, want fallback to root body %q", result.AboutText, "Only root body")
	}
	if result.ContactText != "" {
		t.Errorf("ContactText = %q, want empty (no contact page exists)", result.ContactText)
	}
}
