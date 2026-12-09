package tools

import (
	"context"
	"strings"
	"testing"

	"github.com/kinorai/omnifeed/internal/domain"
	"github.com/kinorai/omnifeed/internal/engine"
	"github.com/kinorai/omnifeed/internal/engine/reddit"
	"github.com/kinorai/omnifeed/internal/transport/mcp"
)

// Both tools are read-only web reads. They must advertise readOnlyHint +
// openWorldHint so clients don't treat them as potentially destructive (the
// MCP default when annotations are absent) and gate them behind a prompt.
func TestTools_AnnotatedReadOnly(t *testing.T) {
	cases := map[string]mcp.Tool{
		"fetch_url":  FetchURL(nil, reddit.Options{}, nil, 0, false, false),
		"web_search": WebSearch(nil, 10, nil),
	}
	for name, tool := range cases {
		t.Run(name, func(t *testing.T) {
			if tool.Annotations["readOnlyHint"] != true {
				t.Errorf("readOnlyHint: got %v, want true", tool.Annotations["readOnlyHint"])
			}
			if tool.Annotations["openWorldHint"] != true {
				t.Errorf("openWorldHint: got %v, want true", tool.Annotations["openWorldHint"])
			}
		})
	}
}

// Claude Code caps a tool's text result at ~25k tokens unless the tool declares
// anthropic/maxResultSizeChars in tools/list; without it, a large page is
// spooled to a file instead of reaching the model. Only fetch_url returns page
// text, so only fetch_url declares it.
func TestFetchURL_DeclaresMaxResultSizeAnnotation(t *testing.T) {
	fetch := FetchURL(nil, reddit.Options{}, nil, 0, false, false)
	if got := fetch.Meta["anthropic/maxResultSizeChars"]; got != MaxFetchChars {
		t.Errorf("fetch_url _meta[anthropic/maxResultSizeChars]: got %v, want %d", got, MaxFetchChars)
	}
	if search := WebSearch(nil, 10, nil); search.Meta != nil {
		t.Errorf("web_search must not declare _meta, got %v", search.Meta)
	}
}

func TestFetchURL_SizeParamsInSchema(t *testing.T) {
	props := FetchURL(nil, reddit.Options{}, nil, 120000, false, false).
		InputSchema["properties"].(map[string]any)
	for _, name := range []string{"max_chars", "start_char"} {
		p, isObject := props[name].(map[string]any)
		if !isObject {
			t.Fatalf("%s missing from fetch_url schema", name)
		}
		if p["type"] != "integer" {
			t.Errorf("%s type: got %v, want integer", name, p["type"])
		}
		if p["minimum"] != 0 {
			t.Errorf("%s minimum: got %v, want 0", name, p["minimum"])
		}
		if desc, _ := p["description"].(string); !strings.Contains(desc, "arkdown") {
			t.Errorf("%s description must say it is markdown-only, got %q", name, desc)
		}
	}
}

// max_comments must state the HN default and absolute cap, and that the cut is
// breadth-first — callers size requests from this text.
func TestFetchURL_MaxCommentsDescription(t *testing.T) {
	props := FetchURL(nil, reddit.Options{}, nil, 120000, false, false).
		InputSchema["properties"].(map[string]any)
	desc, _ := props["max_comments"].(map[string]any)["description"].(string)
	for _, want := range []string{"Hacker News 500", "up to 5000", "breadth-first", "total_comments", "truncated"} {
		if !strings.Contains(desc, want) {
			t.Errorf("max_comments description missing %q: %q", want, desc)
		}
	}
}

// stubEngine returns a fixed Document for any URL.
type stubEngine struct{ doc domain.Document }

func (stubEngine) Name() string        { return "stub" }
func (stubEngine) Matches(string) bool { return true }
func (e stubEngine) Crawl(context.Context, string, domain.EngineOptions) (domain.Document, error) {
	return e.doc, nil
}

func stubRegistry(content, contentType string) *engine.Registry {
	return engine.New().Fallback(stubEngine{doc: domain.Document{
		PageContent: content,
		Metadata: map[string]string{
			"source":              "https://example.com/page",
			domain.ContentTypeKey: contentType,
		},
	}})
}

func TestFetchURL_SizeControl(t *testing.T) {
	const markdown = "0123456789abcdefghij" // 20 chars

	cases := []struct {
		name           string
		content        string
		contentType    string
		serverDefault  int
		args           map[string]any
		wantText       string
		wantMetaAbsent bool
		wantTruncated  string
		wantTotal      string
		wantNextStart  string
	}{
		{
			name:    "caller max_chars wins over the server default",
			content: markdown, contentType: domain.ContentTypeMarkdown,
			serverDefault: 15,
			args:          map[string]any{"url": "https://example.com/page", "max_chars": float64(5)},
			wantText:      "01234",
			wantTruncated: "true", wantTotal: "20", wantNextStart: "5",
		},
		{
			name:    "server default applies when max_chars is omitted",
			content: markdown, contentType: domain.ContentTypeMarkdown,
			serverDefault: 8,
			args:          map[string]any{"url": "https://example.com/page"},
			wantText:      "01234567",
			wantTruncated: "true", wantTotal: "20", wantNextStart: "8",
		},
		{
			name:    "max_chars 0 falls back to the server default",
			content: markdown, contentType: domain.ContentTypeMarkdown,
			serverDefault: 8,
			args:          map[string]any{"url": "https://example.com/page", "max_chars": float64(0)},
			wantText:      "01234567",
			wantTruncated: "true", wantTotal: "20", wantNextStart: "8",
		},
		{
			name:    "start_char continues from an offset",
			content: markdown, contentType: domain.ContentTypeMarkdown,
			serverDefault: 8,
			args:          map[string]any{"url": "https://example.com/page", "start_char": float64(8)},
			wantText:      "89abcdef",
			wantTruncated: "true", wantTotal: "20", wantNextStart: "16",
		},
		{
			name:    "server default 0 means unlimited",
			content: markdown, contentType: domain.ContentTypeMarkdown,
			serverDefault:  0,
			args:           map[string]any{"url": "https://example.com/page"},
			wantText:       markdown,
			wantMetaAbsent: true,
		},
		{
			name:    "content under the cap is untouched",
			content: markdown, contentType: domain.ContentTypeMarkdown,
			serverDefault:  500,
			args:           map[string]any{"url": "https://example.com/page"},
			wantText:       markdown,
			wantMetaAbsent: true,
		},
		{
			// Byte-cutting TOON would leave its length markers describing rows
			// that are no longer there.
			name:    "TOON content is never truncated",
			content: markdown, contentType: domain.ContentTypeTOON,
			serverDefault:  5,
			args:           map[string]any{"url": "https://example.com/page", "max_chars": float64(5)},
			wantText:       markdown,
			wantMetaAbsent: true,
		},
		{
			name:    "JSON content is never truncated",
			content: markdown, contentType: "json",
			serverDefault:  5,
			args:           map[string]any{"url": "https://example.com/page", "max_chars": float64(5)},
			wantText:       markdown,
			wantMetaAbsent: true,
		},
		{
			name:    "start_char past the end says so instead of returning empty",
			content: markdown, contentType: domain.ContentTypeMarkdown,
			serverDefault: 8,
			args:          map[string]any{"url": "https://example.com/page", "start_char": float64(20)},
			wantText:      "[omnifeed: no content at offset 20 — total 20 characters]",
			wantTruncated: "false", wantTotal: "20", wantNextStart: "20",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tool := FetchURL(stubRegistry(tc.content, tc.contentType), reddit.Options{}, nil, tc.serverDefault, false, false)
			res, err := tool.Handle(context.Background(), tc.args)
			if err != nil {
				t.Fatalf("Handle: %v", err)
			}

			text, marker := res.Text, ""
			if i := strings.Index(text, "\n\n[omnifeed: content truncated"); i >= 0 {
				text, marker = text[:i], text[i+2:]
			}
			if text != tc.wantText {
				t.Errorf("text: got %q, want %q", text, tc.wantText)
			}
			if res.Meta["source"] != "https://example.com/page" {
				t.Errorf("engine metadata must survive: got %v", res.Meta)
			}

			if tc.wantMetaAbsent {
				if marker != "" {
					t.Errorf("unexpected truncation marker: %q", marker)
				}
				for _, k := range []string{"truncated", "total_chars", "next_start_char"} {
					if v, exists := res.Meta[k]; exists {
						t.Errorf("meta[%s] must be absent, got %q", k, v)
					}
				}
				return
			}

			want := map[string]string{
				"truncated":       tc.wantTruncated,
				"total_chars":     tc.wantTotal,
				"next_start_char": tc.wantNextStart,
			}
			for k, v := range want {
				if res.Meta[k] != v {
					t.Errorf("meta[%s]: got %q, want %q", k, res.Meta[k], v)
				}
			}
			if tc.wantTruncated == "true" {
				wantMarker := "[omnifeed: content truncated at " + tc.wantNextStart + " of " + tc.wantTotal +
					" characters. Call fetch_url again with start_char=" + tc.wantNextStart + " to continue.]"
				if marker != wantMarker {
					t.Errorf("marker:\n got %q\nwant %q", marker, wantMarker)
				}
			}
		})
	}
}

// A caller asking for more than the annotation ceiling is clamped, not honored.
func TestFetchURL_MaxCharsClampedToCeiling(t *testing.T) {
	if got := resolveMaxChars(map[string]any{"max_chars": float64(MaxFetchChars + 1)}, 100); got != MaxFetchChars {
		t.Errorf("resolveMaxChars: got %d, want %d", got, MaxFetchChars)
	}
}

// optsCapturingEngine records the EngineOptions it was crawled with.
type optsCapturingEngine struct {
	got *domain.EngineOptions
}

func (optsCapturingEngine) Name() string        { return "capture" }
func (optsCapturingEngine) Matches(string) bool { return true }
func (e optsCapturingEngine) Crawl(_ context.Context, _ string, opts domain.EngineOptions) (domain.Document, error) {
	*e.got = opts
	return domain.Document{PageContent: "ok", Metadata: map[string]string{domain.ContentTypeKey: domain.ContentTypeMarkdown}}, nil
}

// The scan_full_page tool argument must reach the engine as the tri-state
// option: absent = nil (deployment default), true/false = explicit override.
func TestFetchURL_ScanFullPageArg(t *testing.T) {
	var got domain.EngineOptions
	reg := engine.New().Fallback(optsCapturingEngine{got: &got})
	tool := FetchURL(reg, reddit.Options{}, nil, 0, false, false)

	if _, err := tool.Handle(context.Background(), map[string]any{"url": "https://example.com/feed"}); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if got.ScanFullPage != nil {
		t.Errorf("absent arg: ScanFullPage = %v, want nil", *got.ScanFullPage)
	}

	if _, err := tool.Handle(context.Background(), map[string]any{"url": "https://example.com/feed", "scan_full_page": true}); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if got.ScanFullPage == nil || !*got.ScanFullPage {
		t.Errorf("scan_full_page=true: ScanFullPage = %v, want true", got.ScanFullPage)
	}

	if _, err := tool.Handle(context.Background(), map[string]any{"url": "https://example.com/feed", "scan_full_page": false}); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if got.ScanFullPage == nil || *got.ScanFullPage {
		t.Errorf("scan_full_page=false: ScanFullPage = %v, want false", got.ScanFullPage)
	}
}

// The comment-cap arguments must reach BOTH engines: max_comments/max_top_level
// are shared by Reddit and Hacker News, and max_per_subtree is HN-only. They
// used to be forwarded to Reddit alone, so an HN fetch silently ignored them.
func TestFetchURL_CommentCapArgs(t *testing.T) {
	var got domain.EngineOptions
	reg := engine.New().Fallback(optsCapturingEngine{got: &got})
	tool := FetchURL(reg, reddit.Options{}, nil, 0, false, false)

	if _, err := tool.Handle(context.Background(), map[string]any{
		"url":             "https://news.ycombinator.com/item?id=1",
		"max_comments":    float64(40),
		"max_top_level":   float64(3),
		"max_per_subtree": float64(12),
	}); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if got.RedditMaxComments != 40 || got.HNMaxComments != 40 {
		t.Errorf("max_comments: reddit=%d hn=%d, want 40/40", got.RedditMaxComments, got.HNMaxComments)
	}
	if got.RedditMaxTopLevel != 3 || got.HNMaxTopLevel != 3 {
		t.Errorf("max_top_level: reddit=%d hn=%d, want 3/3", got.RedditMaxTopLevel, got.HNMaxTopLevel)
	}
	if got.HNMaxPerSubtree != 12 {
		t.Errorf("max_per_subtree: hn=%d, want 12", got.HNMaxPerSubtree)
	}

	// max_per_subtree must be declared in the schema, or no caller can pass it.
	props := tool.InputSchema["properties"].(map[string]any)
	if _, ok := props["max_per_subtree"]; !ok {
		t.Error("max_per_subtree missing from input schema")
	}
}

// format marks the caller as a parser only when it is actually passed: the
// deployment default must leave FormatExplicit false, or every agent call would
// lose the transient-fault fallback.
func TestFetchURL_FormatArgMarksExplicit(t *testing.T) {
	var got domain.EngineOptions
	reg := engine.New().Fallback(optsCapturingEngine{got: &got})
	tool := FetchURL(reg, reddit.Options{Format: "toon"}, nil, 0, false, false)

	if _, err := tool.Handle(context.Background(), map[string]any{"url": "https://example.com/"}); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if got.FormatExplicit || got.RedditFormat != "toon" {
		t.Errorf("absent format: FormatExplicit=%v RedditFormat=%q, want false/toon", got.FormatExplicit, got.RedditFormat)
	}

	for _, f := range []string{"json", "toon"} {
		if _, err := tool.Handle(context.Background(), map[string]any{"url": "https://example.com/", "format": f}); err != nil {
			t.Fatalf("Handle: %v", err)
		}
		if !got.FormatExplicit || got.RedditFormat != f {
			t.Errorf("format=%s: FormatExplicit=%v RedditFormat=%q, want true/%s", f, got.FormatExplicit, got.RedditFormat, f)
		}
	}
}

// The model cannot tell whether the server has an RSSHub, so fetch_url's
// description says which: X search where it works, web_search where it does not.
func TestFetchURL_XTimelinesDescription(t *testing.T) {
	on := FetchURL(nil, reddit.Options{}, nil, 0, true, false).Description
	off := FetchURL(nil, reddit.Options{}, nil, 0, false, false).Description
	if !strings.Contains(on, "x.com/search?q=") || strings.Contains(on, "not available") {
		t.Errorf("with RSSHub the description must offer X search: %q", on)
	}
	if strings.Contains(off, "x.com/search?q=") || !strings.Contains(off, "site='x.com'") {
		t.Errorf("without RSSHub the description must send X searches to web_search: %q", off)
	}
}

// YouTube comments need an API key: without one, no text may promise them.
func TestFetchURL_YouTubeCommentsDescription(t *testing.T) {
	text := func(tool mcp.Tool) string {
		props := tool.InputSchema["properties"].(map[string]any)
		return tool.Description + props["sort"].(map[string]any)["description"].(string) +
			props["max_comments"].(map[string]any)["description"].(string)
	}
	on := text(FetchURL(nil, reddit.Options{}, nil, 0, false, true))
	off := text(FetchURL(nil, reddit.Options{}, nil, 0, false, false))
	for _, want := range []string{"top comments", "point here", "[creator]", "'new' = newest comments", "default 20", "up to 100", "start_char"} {
		if !strings.Contains(on, want) {
			t.Errorf("with a key the text must say %q", want)
		}
	}
	if strings.Contains(off, "comments c1") || strings.Contains(off, "YouTube videos: ") || strings.Contains(off, "top comments") {
		t.Errorf("without a key the text must not promise YouTube comments: %q", off)
	}
}

// sort reaches YouTube only as "new", its one order that is not the default,
// so every other value shares the default page's cache key.
func TestFetchURL_YouTubeOptions(t *testing.T) {
	var got domain.EngineOptions
	tool := FetchURL(engine.New().Fallback(optsCapturingEngine{got: &got}), reddit.Options{}, nil, 0, false, true)
	for _, tc := range []struct {
		sort, want string
	}{{"new", "new"}, {"top", ""}, {"confidence", ""}} {
		if _, err := tool.Handle(context.Background(), map[string]any{"url": "https://example.com/", "sort": tc.sort, "max_comments": float64(50)}); err != nil {
			t.Fatalf("Handle: %v", err)
		}
		if got.YouTubeSort != tc.want || got.YouTubeMaxComments != 50 {
			t.Errorf("sort=%s: YouTubeSort=%q YouTubeMaxComments=%d, want %q/50", tc.sort, got.YouTubeSort, got.YouTubeMaxComments, tc.want)
		}
	}
}
