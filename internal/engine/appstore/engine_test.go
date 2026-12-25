package appstore

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/kinorai/omnifeed/internal/domain"
	"github.com/kinorai/omnifeed/internal/httpx"
)

func TestParseTarget(t *testing.T) {
	for _, tc := range []struct {
		url, country, id string
		ok               bool
	}{
		{"https://apps.apple.com/us/app/signal-private-messenger/id874139669", "us", "874139669", true},
		{"https://apps.apple.com/fr/app/id874139669?l=en", "fr", "874139669", true},
		{"https://apps.apple.com/app/signal/id874139669/", "us", "874139669", true},
		{"https://itunes.apple.com/us/app/signal-private-messenger/id874139669?mt=8", "us", "874139669", true},
		{"https://evil-apps.apple.com.example/us/app/x/id1", "", "", false},
		{"https://APPS.apple.com/US/app/Signal/ID874139669", "us", "874139669", true},
		{"https://apps.apple.com/us/developer/signal-messenger-llc/id874139668", "", "", false},
		{"https://apps.apple.com/us/charts/iphone", "", "", false},
		{"https://apps.apple.com/us/app/signal/idabc", "", "", false},
		{"https://example.com/us/app/signal/id874139669", "", "", false},
	} {
		got, ok := parseTarget(tc.url)
		if ok != tc.ok || got.country != tc.country || got.id != tc.id {
			t.Errorf("parseTarget(%q) = %+v, %v; want {%s %s}, %v", tc.url, got, ok, tc.country, tc.id, tc.ok)
		}
	}
}

// fakeAPI serves the catalog lookup and the reviews feed from fixtures; a route
// mapped to an int answers that status.
func fakeAPI(t *testing.T, routes map[string]any) (*httptest.Server, *[]string) {
	t.Helper()
	var hits []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits = append(hits, r.URL.RequestURI())
		for prefix, v := range routes {
			if !strings.HasPrefix(r.URL.RequestURI(), prefix) {
				continue
			}
			switch v := v.(type) {
			case int:
				w.WriteHeader(v)
			case string:
				b, err := os.ReadFile("testdata/" + v)
				if err != nil {
					t.Fatal(err)
				}
				_, _ = w.Write(b)
			}
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

const signal = "https://apps.apple.com/us/app/signal-private-messenger/id874139669"

func TestCrawlListingAndReviews(t *testing.T) {
	srv, hits := fakeAPI(t, map[string]any{
		"/lookup?":                 "lookup.json",
		"/us/rss/customerreviews/": "reviews.json",
	})
	doc, err := New(Config{Client: httpx.New(nil), APIBase: srv.URL}).Crawl(context.Background(), signal, domain.EngineOptions{})
	if err != nil {
		t.Fatalf("Crawl: %v", err)
	}
	for _, want := range []string{
		"# Signal - Private Messenger",
		"- Rating: 4.73 out of 5 from 1,120,913 ratings (US store)",
		"- Version: 8.38.1 (2026-11-25)",
		"- Requires: iOS 15.0",
		"## What's new\n\nBug fixes and improvements.",
		"## Reviews (latest 3 in the US store)",
		"**A title** by reviewer",
		"  Works well.\n  Second line.",
	} {
		if !strings.Contains(doc.PageContent, want) {
			t.Errorf("content lacks %q:\n%s", want, doc.PageContent)
		}
	}
	if doc.Metadata["reviews"] != "3" || doc.Metadata[domain.ContentTypeKey] != domain.ContentTypeMarkdown {
		t.Errorf("meta = %v", doc.Metadata)
	}
	if got := (*hits)[0]; !strings.Contains(got, "id=874139669") || !strings.Contains(got, "country=us") {
		t.Errorf("lookup request = %s", got)
	}
}

// A feed with one review writes the entry as an object, not a one-item array.
func TestCrawlSingleReview(t *testing.T) {
	srv, _ := fakeAPI(t, map[string]any{"/lookup?": "lookup.json", "/us/rss/": "reviews_single.json"})
	doc, err := New(Config{Client: httpx.New(nil), APIBase: srv.URL}).Crawl(context.Background(), signal, domain.EngineOptions{})
	if err != nil || doc.Metadata["reviews"] != "1" {
		t.Fatalf("Crawl = %v, meta %v", err, doc.Metadata)
	}
}

// A failed reviews feed keeps the listing and says the reviews are missing.
func TestCrawlReviewsFailureKeepsListing(t *testing.T) {
	srv, _ := fakeAPI(t, map[string]any{"/lookup?": "lookup.json", "/us/rss/": http.StatusForbidden})
	doc, err := New(Config{Client: httpx.New(nil), APIBase: srv.URL}).Crawl(context.Background(), signal, domain.EngineOptions{})
	if err != nil {
		t.Fatalf("Crawl: %v", err)
	}
	if !strings.Contains(doc.PageContent, "# Signal") || !strings.Contains(doc.PageContent, "the reviews feed failed") {
		t.Errorf("content:\n%s", doc.PageContent)
	}
	if doc.Metadata["reviews_error"] == "" {
		t.Errorf("meta = %v, want reviews_error", doc.Metadata)
	}
	// Partial, so the response cache does not keep the page without reviews.
	if doc.Metadata[domain.PartialKey] != "true" || doc.Metadata[domain.PartialReasonKey] != string(domain.KindHTTP403) {
		t.Errorf("partial = %q, reason %q; want true, http_403", doc.Metadata[domain.PartialKey], doc.Metadata[domain.PartialReasonKey])
	}
}

// An unknown id is a final not_found: Apple's own page would render a store
// front that reads as a success.
func TestCrawlUnknownAppIsFinal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"resultCount":0,"results":[]}`))
	}))
	t.Cleanup(srv.Close)
	e := New(Config{Client: httpx.New(nil), APIBase: srv.URL})
	_, err := e.Crawl(context.Background(), "https://apps.apple.com/us/app/id1", domain.EngineOptions{})
	var fe *domain.FetchError
	if !errors.As(err, &fe) || fe.Kind != domain.KindNotFound || !domain.IsNoFallback(err) {
		t.Fatalf("err = %v, want a final not_found", err)
	}
	// A link with no store was looked up in the default store only: not final.
	_, err = e.Crawl(context.Background(), "https://apps.apple.com/app/id1", domain.EngineOptions{})
	if !errors.As(err, &fe) || fe.Kind != domain.KindNotFound || domain.IsNoFallback(err) {
		t.Fatalf("err = %v, want a not_found the fallback may retry", err)
	}
}

// A non-200 from the catalog surfaces as a typed FetchError that the registry
// may still hand to the generic fallback.
func TestCrawlLookupStatus(t *testing.T) {
	srv, _ := fakeAPI(t, map[string]any{"/lookup?": http.StatusTooManyRequests})
	_, err := New(Config{Client: httpx.New(nil), APIBase: srv.URL}).Crawl(context.Background(), signal, domain.EngineOptions{})
	var fe *domain.FetchError
	if !errors.As(err, &fe) || fe.Kind != domain.KindHTTP429 || domain.IsNoFallback(err) {
		t.Fatalf("err = %v, want a retryable http_429", err)
	}
}
