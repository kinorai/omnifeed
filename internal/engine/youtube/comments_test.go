package youtube

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	yt "github.com/kkdai/youtube/v2"

	"github.com/kinorai/omnifeed/internal/domain"
	"github.com/kinorai/omnifeed/internal/httpx"
)

// thread is one commentThreads item: a top-level comment and its replies, each
// "author|channel id|likes|text".
func thread(top string, replies ...string) string {
	rs := make([]string, len(replies))
	for i, r := range replies {
		rs[i] = apiCommentJSON(r)
	}
	return fmt.Sprintf(`{"snippet":{"topLevelComment":%s},"replies":{"comments":[%s]}}`, apiCommentJSON(top), strings.Join(rs, ","))
}

func apiCommentJSON(spec string) string {
	f := strings.SplitN(spec, "|", 4)
	return fmt.Sprintf(`{"snippet":{"authorDisplayName":%q,"authorChannelId":{"value":%q},"likeCount":%s,`+
		`"publishedAt":"2025-02-06T10:00:00Z","textDisplay":%q}}`, f[0], f[1], f[2], f[3])
}

// commentsAPI fakes commentThreads.list: pages[token] answers that page token
// ("" is the first page). It records every query it got.
func commentsAPI(t *testing.T, status int, pages map[string]string) (*httptest.Server, *[]string) {
	t.Helper()
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/commentThreads" || r.Header.Get("X-Goog-Api-Key") != "k3y" || r.URL.Query().Has("key") {
			t.Errorf("request %s, key header %q: the key must travel in the header only", r.URL, r.Header.Get("X-Goog-Api-Key"))
		}
		got = append(got, r.URL.RawQuery)
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, pages[r.URL.Query().Get("pageToken")])
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

func withComments(srv *httptest.Server, src source) *Engine {
	return newEngine(src, Config{Client: httpx.New(nil), APIKey: "k3y", APIBase: srv.URL})
}

func karpathy() *yt.Video {
	v := talk()
	v.ChannelID = "UCkarpathy"
	return v
}

func TestCrawlComments(t *testing.T) {
	srv, queries := commentsAPI(t, http.StatusOK, map[string]string{"": `{"nextPageToken":"p2","items":[` +
		thread("@ana|UCana|1840|The part at 1:05 is outdated, and 1:00:10 too",
			"@AndrejKarpathy|UCkarpathy|912|yep, see 1:05 again") + "," +
		thread("@bob|UCbob|3|Does this\nwork on Windows? 9:99 99:00:00") + `]}`})
	src := &fakeSource{vid: karpathy(), tr: yt.VideoTranscript{
		{Text: "intro", StartMs: 0},
		{Text: "a minute later", StartMs: 61000},
		{Text: "an hour in", StartMs: 3_600_000},
	}}
	doc, err := withComments(srv, src).Crawl(context.Background(), watch, domain.EngineOptions{YouTubeMaxComments: 3})
	if err != nil {
		t.Fatalf("Crawl: %v", err)
	}
	for _, want := range []string{
		"## Comments (top, 2 shown, more on YouTube)\n\n" +
			"- **c1** @ana · 1,840 likes · 2025-02-06 — The part at 1:05 is outdated, and 1:00:10 too\n" +
			"  - **c2** @AndrejKarpathy [creator] · 912 likes · 2025-02-06 — yep, see 1:05 again\n" +
			"- **c3** @bob · 3 likes · 2025-02-06 — Does this work on Windows? 9:99 99:00:00\n",
		"[0:00] intro\n",
		"[1:01] a minute later (comments c1, c2 point here)\n",
		"[1:00:00] an hour in (comments c1 point here)\n",
	} {
		if !strings.Contains(doc.PageContent, want) {
			t.Errorf("content lacks %q:\n%s", want, doc.PageContent)
		}
	}
	if strings.Index(doc.PageContent, "## Comments") > strings.Index(doc.PageContent, "## Transcript") {
		t.Error("comments must come before the transcript, so max_chars never cuts them")
	}
	if doc.Metadata["comments"] != "2" || doc.Metadata[domain.PartialKey] != "" {
		t.Errorf("meta = %v", doc.Metadata)
	}
	if len(*queries) != 1 || !strings.Contains((*queries)[0], "maxResults=3") || !strings.Contains((*queries)[0], "order=relevance") {
		t.Errorf("queries = %v, want one page of 3 by relevance", *queries)
	}
}

// Each comment keeps 2 replies, the creator's first, then the most liked;
// sort new asks for the newest.
func TestCommentsBestRepliesAndSort(t *testing.T) {
	srv, queries := commentsAPI(t, http.StatusOK, map[string]string{
		"": `{"items":[` + thread("@a|A|1|one", "@b|B|1|meh", "@c|C|50|liked", "@d|D|9|nine", "@AndrejKarpathy|UCkarpathy|0|creator") + `]}`,
	})
	doc, err := withComments(srv, &fakeSource{vid: karpathy()}).
		Crawl(context.Background(), watch, domain.EngineOptions{YouTubeSort: "new"})
	if err != nil {
		t.Fatalf("Crawl: %v", err)
	}
	if !strings.Contains(doc.PageContent, "## Comments (newest, 1 shown)\n\n- **c1** @a") ||
		!strings.Contains(doc.PageContent, "  - **c2** @AndrejKarpathy [creator]") ||
		!strings.Contains(doc.PageContent, "  - **c3** @c ") || strings.Contains(doc.PageContent, "nine") || strings.Contains(doc.PageContent, "meh") {
		t.Errorf("content:\n%s", doc.PageContent)
	}
	if len(*queries) != 1 || !strings.Contains((*queries)[0], "maxResults=20") || !strings.Contains((*queries)[0], "order=time") {
		t.Errorf("queries = %v, want one page of 20, newest first", *queries)
	}
}

func TestCommentsCappedAtMax(t *testing.T) {
	srv, queries := commentsAPI(t, http.StatusOK, map[string]string{"": `{"items":[]}`})
	if _, err := withComments(srv, &fakeSource{vid: karpathy()}).
		Crawl(context.Background(), watch, domain.EngineOptions{YouTubeMaxComments: 10_000}); err != nil {
		t.Fatalf("Crawl: %v", err)
	}
	if !strings.Contains((*queries)[0], "maxResults=100") {
		t.Errorf("queries = %v, want the API's page ceiling", *queries)
	}
}

// A comments failure never fails the page. Only a transient one marks it
// partial: a used-up quota would otherwise keep every video out of the cache.
func TestCommentsFailures(t *testing.T) {
	for _, tc := range []struct {
		name, body, note string
		status           int
		partial          bool
	}{
		{"none", `{"items":[]}`, "This video has no comments.", http.StatusOK, false},
		{"disabled", `{"error":{"errors":[{"reason":"commentsDisabled"}]}}`, "note: Comments are turned off for this video.", http.StatusForbidden, false},
		{"quota", `{"error":{"errors":[{"reason":"quotaExceeded"}]}}`, "note: Comments could not be read: the YouTube API quota is used up for today.", http.StatusForbidden, false},
		{"bad key", `{"error":{"errors":[{"reason":"badRequest"}],"message":"API key not valid"}}`, "note: Comments could not be read. The rest", http.StatusBadRequest, false},
	} {
		srv, _ := commentsAPI(t, tc.status, map[string]string{"": tc.body})
		doc, err := withComments(srv, &fakeSource{vid: karpathy()}).Crawl(context.Background(), watch, domain.EngineOptions{})
		if err != nil {
			t.Fatalf("%s: Crawl: %v", tc.name, err)
		}
		if !strings.Contains(doc.PageContent, tc.note) || (doc.Metadata[domain.PartialKey] == "true") != tc.partial {
			t.Errorf("%s: meta %v content:\n%s", tc.name, doc.Metadata, doc.PageContent)
		}
	}
}

func TestTransientComments(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{&domain.FetchError{Kind: domain.KindUpstreamError, StatusCode: 503}, true},
		{&domain.FetchError{Kind: domain.KindUpstreamError}, true}, // no response
		{&domain.FetchError{Kind: domain.KindHTTP429, StatusCode: 403}, false},
		{&domain.FetchError{Kind: domain.KindHTTP429, StatusCode: 429}, true}, // a rate limit, not the daily quota
		{&domain.FetchError{Kind: domain.KindUpstreamError, StatusCode: 400}, false},
		{errors.New("boom"), true},
	} {
		if got := transientComments(ctx, tc.err); got != tc.want {
			t.Errorf("%v: transient = %v, want %v", tc.err, got, tc.want)
		}
	}
}

// A time quoted before the first transcript segment points at the first paragraph.
func TestCommentPointerBeforeTranscript(t *testing.T) {
	v := karpathy()
	cs := commentSection{on: true, order: "top", list: commentList{threads: []comment{{author: "@a", text: "at 0:02"}}}}
	out := render(v, yt.VideoTranscript{{Text: "hello", StartMs: 5000}}, "en", true, "", cs)
	if !strings.Contains(out, "[0:05] hello (comments c1 point here)") {
		t.Errorf("content:\n%s", out)
	}
}

// Without a key the page carries no comments section and makes no API call.
func TestNoKeyNoComments(t *testing.T) {
	doc, err := newEngine(&fakeSource{vid: karpathy()}, Config{}).Crawl(context.Background(), watch, domain.EngineOptions{})
	if err != nil || strings.Contains(doc.PageContent, "Comments") {
		t.Errorf("err %v, content:\n%s", err, doc.PageContent)
	}
}

func TestTimestamps(t *testing.T) {
	got := timestamps("at 1:05, again 1:05, 12:61, 1:02:03 and 4:00:00", time.Hour+5*time.Minute)
	want := []time.Duration{65 * time.Second, time.Hour + 2*time.Minute + 3*time.Second}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("= %v, want %v", got, want)
	}
}
