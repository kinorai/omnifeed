package reddit

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/kinorai/omnifeed/internal/domain"
	"github.com/kinorai/omnifeed/internal/httpx"
)

// partialEngine wires a Reddit engine to a fake Reddit that serves the
// reddit_old.json thread and answers every /api/morechildren round with more.
// The fetcher is a direct one: only a direct method expands a thread.
func partialEngine(t *testing.T, more func(r *http.Request) *http.Response) *Engine {
	t.Helper()
	thread := string(mustReadFixture(t, "reddit_old.json"))
	return New(Config{
		Fetcher: cookieFetcher(func(r *http.Request) *http.Response {
			if strings.Contains(r.URL.Path, "/api/morechildren") {
				return more(r)
			}
			return reply(r, 200, thread, nil)
		}),
		Limiter: httpx.NewDomainLimiter(2, 0),
		DefaultOpts: Options{
			Format:    "toon",
			MaxRounds: 3,
		},
	})
}

const partialURL = "https://www.reddit.com/r/news/comments/1t056xf/oxycontin_maker_purdue_pharma"

// A morechildren round that Reddit blocks mid-crawl must not pass for a
// complete thread: the crawl succeeds with what it has, flagged partial in
// _meta and with a note an agent reading only the body will see.
func TestCrawl_BlockedMoreChildrenMarksPartial(t *testing.T) {
	for _, format := range []string{"toon", "json"} {
		t.Run(format, func(t *testing.T) {
			e := partialEngine(t, func(r *http.Request) *http.Response { return reply(r, 429, "Too Many Requests", nil) })
			doc, err := e.Crawl(context.Background(), partialURL, domain.EngineOptions{RedditFormat: format})
			if err != nil {
				t.Fatalf("Crawl: %v (a blocked expansion round must not fail the crawl)", err)
			}
			if doc.Metadata[domain.PartialKey] != "true" {
				t.Fatalf("partial = %q, want true; meta=%v", doc.Metadata[domain.PartialKey], doc.Metadata)
			}
			if got := doc.Metadata[domain.PartialReasonKey]; got != string(domain.KindHTTP429) {
				t.Errorf("partial_reason = %q, want %s", got, domain.KindHTTP429)
			}
			if doc.Metadata["missing_replies"] == "" || doc.Metadata["missing_replies"] == "0" {
				t.Errorf("missing_replies = %q, want > 0", doc.Metadata["missing_replies"])
			}
			wantNote := doc.Metadata["missing_replies"] + " more replies could not be loaded (http_429)"
			switch format {
			case "toon":
				first, _, _ := strings.Cut(doc.PageContent, "\n")
				if first != "note: "+wantNote {
					t.Errorf("first body line = %q, want %q", first, "note: "+wantNote)
				}
			case "json":
				var v map[string]any
				if err := json.Unmarshal([]byte(doc.PageContent), &v); err != nil {
					t.Fatalf("partial JSON body no longer parses: %v", err)
				}
				if v["note"] != wantNote {
					t.Errorf("json note = %v, want %q", v["note"], wantNote)
				}
			}
		})
	}
}

// Running out of the caller's round budget is not a failure: no partial flag,
// no note.
func TestCrawl_CompleteExpansionIsNotPartial(t *testing.T) {
	more := string(mustReadFixture(t, "morechildren.json"))
	e := partialEngine(t, func(r *http.Request) *http.Response { return reply(r, 200, more, nil) })
	doc, err := e.Crawl(context.Background(), partialURL, domain.EngineOptions{})
	if err != nil {
		t.Fatalf("Crawl: %v", err)
	}
	if _, ok := doc.Metadata[domain.PartialKey]; ok {
		t.Errorf("partial set on a clean crawl: %v", doc.Metadata)
	}
	if strings.HasPrefix(doc.PageContent, "note:") {
		t.Errorf("clean crawl body starts with a note: %.80q", doc.PageContent)
	}
}

// A morechildren answer that brings back none of the requested IDs (Reddit
// dropped them, or refused the round in json.errors) leaves the gaps in
// place: the replies are still missing, never silently gone.
func TestCrawl_UnfilledMoreChildrenKeepsGaps(t *testing.T) {
	gapsOf := func(more string) string {
		e := partialEngine(t, func(r *http.Request) *http.Response { return reply(r, 200, more, nil) })
		doc, err := e.Crawl(context.Background(), partialURL, domain.EngineOptions{})
		if err != nil {
			t.Fatalf("Crawl: %v", err)
		}
		return doc.Metadata["gaps"] + "/" + doc.Metadata[domain.PartialReasonKey]
	}
	unexpanded := func() string {
		e := partialEngine(t, func(r *http.Request) *http.Response { return reply(r, 500, "", nil) })
		doc, _ := e.Crawl(context.Background(), partialURL, domain.EngineOptions{RedditMaxRounds: new(int)})
		return doc.Metadata["gaps"]
	}()
	if got := gapsOf(`{"json":{"errors":[],"data":{"things":[]}}}`); got != unexpanded+"/" {
		t.Errorf("empty answer: gaps/partial_reason = %s, want %s/ (the unexpanded gaps)", got, unexpanded)
	}
	if got := gapsOf(`{"json":{"errors":[["RATELIMIT","you are doing that too much","ratelimit"]],"data":{"things":[]}}}`); got != unexpanded+"/upstream_error" {
		t.Errorf("json.errors answer: gaps/partial_reason = %s, want %s/upstream_error", got, unexpanded)
	}
}

// expand 0 turns expansion off: no /api/morechildren round is sent. Without
// expand the engine's default rounds run.
func TestCrawl_ExpandZeroSendsNoRound(t *testing.T) {
	more := string(mustReadFixture(t, "morechildren.json"))
	for _, tc := range []struct {
		name   string
		rounds *int
		want   bool
	}{{"zero", new(int), false}, {"default", nil, true}} {
		t.Run(tc.name, func(t *testing.T) {
			sent := 0
			e := partialEngine(t, func(r *http.Request) *http.Response {
				sent++
				return reply(r, 200, more, nil)
			})
			if _, err := e.Crawl(context.Background(), partialURL, domain.EngineOptions{RedditMaxRounds: tc.rounds}); err != nil {
				t.Fatalf("Crawl: %v", err)
			}
			if (sent > 0) != tc.want {
				t.Errorf("morechildren rounds sent = %d, want any: %v", sent, tc.want)
			}
		})
	}
}

// The 40-round hard cap holds for the configured default, not only for a
// per-request expand.
func TestResolveOptions_CapsDefaultRounds(t *testing.T) {
	e := New(Config{DefaultOpts: Options{MaxRounds: 200}})
	if got := e.resolveOptions(domain.EngineOptions{}).MaxRounds; got != MaxExpansionRounds {
		t.Errorf("rounds = %d, want %d", got, MaxExpansionRounds)
	}
}
