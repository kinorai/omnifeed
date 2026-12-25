// Package tools defines the MCP tools this proxy exposes — fetch_url and
// web_search. Each constructor binds a use case (the engine registry or a
// searcher) to an mcp.Tool, so the MCP server stays a pure JSON-RPC transport
// and adding a tool never touches the protocol plumbing.
package tools

import (
	"context"
	"encoding/json"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/kinorai/omnifeed/internal/domain"
	"github.com/kinorai/omnifeed/internal/engine"
	"github.com/kinorai/omnifeed/internal/engine/hackernews"
	"github.com/kinorai/omnifeed/internal/engine/reddit"
	"github.com/kinorai/omnifeed/internal/engine/youtube"
	"github.com/kinorai/omnifeed/internal/observability"
	"github.com/kinorai/omnifeed/internal/transport/mcp"
)

// mcpTenant labels MCP-originated calls in metrics; the MCP transport has a
// single shared bearer, so there is no finer-grained tenant to report.
const mcpTenant = "mcp"

// defaultSearchLimit is the result count when the caller omits `limit`.
const defaultSearchLimit = 10

// MaxFetchChars is the ceiling on fetch_url's `max_chars`, and the value
// declared to clients as `anthropic/maxResultSizeChars`. 500000 is the maximum
// that annotation accepts, so a caller can never ask for more text than the
// client is willing to render.
const MaxFetchChars = 500000

// xTimelinesOn and xTimelinesOff are the fetch_url description's X timeline
// sentence: the model cannot tell whether this server has an RSSHub, so the
// description says which, instead of promising an X search that answers
// errNoRSSHub.
const (
	xTimelinesOn = "X search works: x.com/search?q=... runs an X search, operators included (from:, since:, until:, " +
		"min_faves:), newest first and not relevance-ranked, so add min_faves: or from: to cut noise. x.com/{handle} lists a " +
		"profile's recent posts; x.com/home (For you) and x.com/home?f=following (Following) are the server account's own " +
		"feed. Each post comes with its counts; counts_missing marks one whose counts could not load. "
	xTimelinesOff = "X search, profiles and timelines are not available on this server: for an X search, use web_search " +
		"with site='x.com', then fetch the posts it finds. "
)

// youTube* are the sentences about YouTube comments, which exist only when the
// server has a YouTube Data API key.
const (
	youTubeComments = "A YouTube video page lists its top comments before the transcript, numbered c1, c2... with " +
		"replies indented under their comment and [creator] on the channel's own; a transcript paragraph whose time a " +
		"comment quotes ends with \"(comments c1, c4 point here)\", so viewers' corrections and questions show where " +
		"they apply. "
	youTubeSort = " YouTube videos: 'new' = newest comments first; any other value = YouTube's top comments (the default)."
)

// FetchURL returns the `fetch_url` tool: URL → LLM-friendly content via the
// engine registry (a dedicated engine per supported site, crawl4ai fallback
// for the rest).
// defaultMaxChars caps markdown content when the caller omits `max_chars`
// (0 = unlimited); it comes from OMNIFEED_FETCH_MAX_CHARS. xTimelines is
// whether the Twitter engine has an RSSHub, so X search and profiles work.
// ytComments is whether the YouTube engine has an API key, so video pages
// carry comments.
func FetchURL(reg engine.Dispatcher, defaults reddit.Options, metrics *observability.Metrics, defaultMaxChars int, xTimelines, ytComments bool) mcp.Tool {
	xSentence := xTimelinesOff
	if xTimelines {
		xSentence = xTimelinesOn
	}
	ytWhat, ytSentence, ytSort, ytMax := "details and the full transcript", "", "", ""
	if ytComments {
		ytWhat, ytSentence, ytSort = "details, top comments and the full transcript", youTubeComments, youTubeSort
		ytMax = " YouTube videos: top-level comments shown (default " + strconv.Itoa(youtube.DefaultComments) +
			", up to " + strconv.Itoa(youtube.MaxComments) + "), each with at most 2 of the replies YouTube returns: the creator's, then the " +
			"most liked. " +
			"The comments come before the transcript, so a large value moves the transcript further down the page: " +
			"read on with start_char."
	}
	return mcp.Tool{
		Name: "fetch_url",
		Description: "Fetch any URL and return LLM-friendly content. You MUST use it for Reddit and Hacker News URLs. " +
			"These sites are read through their own APIs, not a browser: Reddit and Hacker News threads, GitHub (repos, " +
			"issues, pull requests, files, releases, commits), Stack Exchange questions with their answers, Bluesky posts " +
			"and profiles, Discourse topics, YouTube videos (" + ytWhat + "), App Store app pages (listing " +
			"and reviews) and X/Twitter. Every other URL is rendered by a headless browser as markdown. " + ytSentence +
			"X/Twitter post links (x.com, twitter.com, fxtwitter/fixupx/vxtwitter/fixvx, t.co) return the full post with " +
			"its quote, media alt text, community note, the author's thread and top replies. " + xSentence +
			"Successful results are cached briefly (API reads ~10 min, browser-rendered pages ~30 min; _meta.cache is hit " +
			"or miss, _meta.cached_at says when it was fetched), so re-reading a URL is free — pass no_cache=true only when " +
			"you need content newer than that. " +
			"A Reddit thread whose reply expansion was cut short is flagged _meta.partial with a 'note:' first line.",
		// Read-only and open-world: fetches external pages without mutating
		// anything, so clients can auto-approve it.
		Annotations: map[string]any{
			"readOnlyHint":  true,
			"openWorldHint": true,
		},
		// Raise the client's per-tool text budget to this tool's own ceiling so a
		// large page is truncated by max_chars (with a resumable marker) rather
		// than silently spooled to a file by the client.
		Meta: map[string]any{
			"anthropic/maxResultSizeChars": MaxFetchChars,
		},
		InputSchema: map[string]any{
			"type":     "object",
			"required": []string{"url"},
			"properties": map[string]any{
				"url": map[string]any{
					"type": "string",
					"description": "Absolute http(s) URL to crawl. Reddit subreddit listing URLs honor their own query params: " +
						"`?t=` (hour|day|week|month|year|all — the time window for top/controversial) and `?limit=` (posts to return, 1-100).",
				},
				"format": map[string]any{
					"type": "string",
					"description": "'toon' or 'json'. It picks the output of Reddit ('toon' by default, token-efficient) and of " +
						"X/Twitter posts and timelines (markdown unless this is passed); other sites keep their own format. " +
						"It also changes what a failure returns, on every site: with format set, a failed dedicated engine " +
						"returns its error. Without it, the URL is rendered by the browser instead, marked by _meta " +
						"fallback_from/fallback_reason and a note on the first line — except after a block or rate limit from " +
						"Reddit or a Discourse forum, which returns the error.",
					"enum": []string{"toon", "json"},
				},
				"expand": map[string]any{
					"type": "integer",
					"description": "Reddit only (ignored elsewhere): how far to expand collapsed reply branches; 0 turns expansion " +
						"off. Read through Reddit's API, it is the number of /api/morechildren rounds (up to " +
						strconv.Itoa(reddit.MaxExpansionRounds) + ", about 100 comments each); read through the browser, the " +
						"number of \"more replies\" clicks (up to 10). Each round or click spends Reddit's tight rate budget.",
				},
				"limit": map[string]any{
					"type": "integer",
					"description": "Reddit threads only (ignored elsewhere): max comments to fetch in the initial tree (Reddit `limit`). " +
						"It does not apply to subreddit listings — those take their post count from the URL's own `?limit=`.",
				},
				"depth": map[string]any{
					"type": "integer",
					"description": "Reddit only (ignored elsewhere — Hacker News included): max nesting depth of the comment tree " +
						"(Reddit `depth`). There is deliberately no depth cap for Hacker News: HN's best comments are often deep in " +
						"a branch, so use max_per_subtree to bound an HN thread instead.",
				},
				"sort": map[string]any{
					"type":        "string",
					"description": "Reddit: comment sort order ('confidence' = best)." + ytSort,
					"enum":        domain.ValidRedditSorts,
				},
				"max_comments": map[string]any{
					"type": "integer",
					"description": "Reddit and Hacker News threads: hard cap on total comments emitted (0 or omitted = engine " +
						"default; Reddit unlimited, Hacker News " + strconv.Itoa(hackernews.DefaultThreadComments) + "; Hacker News " +
						"accepts up to " + strconv.Itoa(hackernews.AbsoluteMaxThreadComments) + "). Applied last, after the structural " +
						"caps below. The cut is breadth-first: every top-level comment first, then their replies, then the next " +
						"depth, so later top-level threads survive and a reply is never kept without its parent; output keeps the " +
						"original order. The thread header (HN `story`, Reddit `post`) states `total_comments` and `truncated`." + ytMax,
				},
				"max_top_level": map[string]any{
					"type": "integer",
					"description": "Reddit and Hacker News threads: hard cap on top-level comment threads, kept with all their " +
						"replies (0 = unlimited).",
				},
				"max_per_subtree": map[string]any{
					"type": "integer",
					"description": "Hacker News threads only (ignored elsewhere): max comments kept inside EACH top-level thread, " +
						"counting that thread's own root comment (0 = unlimited). Selection is breadth-first per thread — root and " +
						"shallow replies before the deep tail — and output keeps HN's original order. This is the knob to reach for " +
						"on a big HN thread: 12 measured at ~50% of the full-tree bytes while keeping most of the substantive " +
						"comments, whereas max_comments alone is one breadth-first cut over the whole thread that can stop at a shallow depth everywhere.",
				},
				"max_chars": map[string]any{
					"type": "integer",
					"description": "Markdown output only (ignored for TOON and JSON output, which is bounded by the comment caps " +
						"instead): max characters to return, up to " +
						strconv.Itoa(MaxFetchChars) + ". 0 or omitted uses the server default (" + strconv.Itoa(defaultMaxChars) +
						", 0 = unlimited). When content is cut, the reply ends with a marker giving the offset to resume from.",
					"minimum": 0,
				},
				"start_char": map[string]any{
					"type": "integer",
					"description": "Markdown content only: character offset to start from (default 0). Use the start_char value from a " +
						"truncation marker to read the next chunk of the same page.",
					"minimum": 0,
				},
				"scan_full_page": map[string]any{
					"type": "boolean",
					"description": "Generic pages only: scroll the entire page before extraction so append-style infinite feeds load " +
						"their next batches. Costs several extra seconds and can corrupt virtualized pages — set true only for " +
						"feed/listing/gallery URLs where the first fetch clearly missed items.",
				},
				"no_cache": map[string]any{
					"type": "boolean",
					"description": "Skip the response cache and fetch the URL fresh (the fresh result still refreshes the cache). " +
						"Leave unset unless the cached copy (see _meta.cached_at) is too old for your purpose: every uncached Reddit " +
						"fetch spends a tight per-IP rate budget.",
				},
			},
		},
		Handle: crawlHandler(reg, defaults, metrics, defaultMaxChars),
	}
}

func crawlHandler(reg engine.Dispatcher, defaults reddit.Options, metrics *observability.Metrics, defaultMaxChars int) func(context.Context, map[string]any) (mcp.ToolResult, error) {
	return func(ctx context.Context, args map[string]any) (mcp.ToolResult, error) {
		rawURL, _ := args["url"].(string)
		if rawURL == "" {
			return mcp.ToolResult{}, mcp.InvalidParams("missing required argument: url")
		}

		opts := domain.EngineOptions{
			RedditFormat:      defaults.Format,
			RedditKeepDepth:   defaults.KeepDepth,
			RedditKeepCreated: defaults.KeepCreated,
			RedditFetchLimit:  defaults.FetchLimit,
			RedditDepth:       defaults.Depth,
			RedditSort:        defaults.Sort,
			RedditMaxComments: defaults.MaxComments,
			RedditMaxTopLevel: defaults.MaxTopLevel,
		}
		if f, isString := args["format"].(string); isString && (f == "toon" || f == "json") {
			opts.RedditFormat = f
			opts.FormatExplicit = true
		}
		if ex, isNumber := args["expand"].(float64); isNumber && ex >= 0 {
			rounds := int(ex)
			opts.RedditMaxRounds = &rounds
		}
		if l, isNumber := args["limit"].(float64); isNumber && l >= 1 {
			opts.RedditFetchLimit = int(l)
		}
		if d, isNumber := args["depth"].(float64); isNumber && d >= 1 {
			opts.RedditDepth = int(d)
		}
		if s, isString := args["sort"].(string); isString && domain.ValidRedditSort(s) {
			opts.RedditSort = s
			// YouTube has two orders; only "new" differs from its default,
			// so every other value keeps one cache key.
			if s == "new" {
				opts.YouTubeSort = s
			}
		}
		// max_comments / max_top_level are shared by the Reddit and Hacker News
		// engines: one caller-facing param, one field per engine.
		if mc, isNumber := args["max_comments"].(float64); isNumber && mc >= 0 {
			opts.RedditMaxComments = int(mc)
			opts.HNMaxComments = int(mc)
			opts.YouTubeMaxComments = int(mc)
		}
		if mt, isNumber := args["max_top_level"].(float64); isNumber && mt >= 0 {
			opts.RedditMaxTopLevel = int(mt)
			opts.HNMaxTopLevel = int(mt)
		}
		if mps, isNumber := args["max_per_subtree"].(float64); isNumber && mps >= 0 {
			opts.HNMaxPerSubtree = int(mps)
		}
		if sfp, isBool := args["scan_full_page"].(bool); isBool {
			opts.ScanFullPage = &sfp
		}
		if nc, isBool := args["no_cache"].(bool); isBool {
			opts.NoCache = nc
		}

		start := time.Now()
		engName := engineName(reg, rawURL)
		doc, err := reg.Crawl(ctx, rawURL, opts)
		// omnifeed_response_chars is recorded inside the registry (which knows
		// the engine that actually served a fallback crawl), not here.
		observe(metrics, engName, engine.CacheLabel(reg, doc, err, opts.NoCache), err, start)
		if err != nil {
			return mcp.ToolResult{}, err
		}
		res := sized(doc, resolveMaxChars(args, defaultMaxChars), argInt(args, "start_char"))
		res.Log = map[string]string{"engine": engName}
		return res, nil
	}
}

// resolveMaxChars picks the character cap for this call: a positive caller
// `max_chars` wins (clamped to MaxFetchChars), otherwise the server default.
func resolveMaxChars(args map[string]any, defaultMaxChars int) int {
	if n := argInt(args, "max_chars"); n > 0 {
		return min(n, MaxFetchChars)
	}
	return defaultMaxChars
}

func argInt(args map[string]any, key string) int {
	if n, isNumber := args[key].(float64); isNumber && n > 0 {
		return int(n)
	}
	return 0
}

// sized applies character-window truncation to markdown documents and mirrors
// the offsets into the result _meta so the caller can resume. Structured
// content (TOON/JSON) is returned whole — see domain.TruncatableContentType.
func sized(doc domain.Document, maxChars, startChar int) mcp.ToolResult {
	if !domain.TruncatableContentType(doc.Metadata[domain.ContentTypeKey]) || (maxChars <= 0 && startChar == 0) {
		return mcp.ToolResult{Text: doc.PageContent, Meta: doc.Metadata}
	}

	t := domain.TruncateContent(doc.PageContent, maxChars, startChar)
	if startChar == 0 && !t.Truncated() {
		return mcp.ToolResult{Text: doc.PageContent, Meta: doc.Metadata}
	}

	meta := make(map[string]string, len(doc.Metadata)+3)
	maps.Copy(meta, doc.Metadata)
	meta["truncated"] = strconv.FormatBool(t.Truncated())
	meta["total_chars"] = strconv.Itoa(t.TotalChars)
	meta["next_start_char"] = strconv.Itoa(t.NextStartChar)
	return mcp.ToolResult{Text: t.Text, Meta: meta}
}

// WebSearch returns the `web_search` tool: query → result URLs via the configured
// Searcher (SearXNG). Results feed the `fetch_url` tool, which renders any
// returned URL — reddit.com hits come back as full TOON comment trees.
func WebSearch(searcher domain.Searcher, maxResults int, metrics *observability.Metrics) mcp.Tool {
	return mcp.Tool{
		Name: "web_search",
		Description: "Search the whole web and return result URLs with titles and snippets. You MUST use it for Reddit " +
			"and Hacker News. Follow up with `fetch_url` to read a result: a snippet is not the page. Searches share a " +
			"tight cluster-wide budget, so spend them on distinct angles, never on rephrasings.",
		// Read-only and open-world (see fetch_url).
		Annotations: map[string]any{
			"readOnlyHint":  true,
			"openWorldHint": true,
		},
		InputSchema: map[string]any{
			"type":     "object",
			"required": []string{"query"},
			"properties": map[string]any{
				"query": map[string]any{
					"type": "string",
					"description": "Search query: 3-8 plain keywords, at most one quoted phrase. Operators (OR, site:, " +
						"X's from: or min_faves:) often make it come back empty; use the site parameter instead. An empty [] means " +
						"retry once with fewer words, not that nothing exists.",
				},
				"limit": map[string]any{
					"type":        "integer",
					"description": "Max results to return (1-" + strconv.Itoa(maxResults) + ", default " + strconv.Itoa(defaultSearchLimit) + ").",
				},
				"time_range": map[string]any{
					"type":        "string",
					"description": "Restrict results to a recency window.",
					"enum":        domain.ValidTimeRanges,
				},
				"language": map[string]any{
					"type":        "string",
					"description": "Result language code, e.g. 'en' or 'fr'. Default: upstream setting.",
				},
				"site": map[string]any{
					"type": "string",
					"description": "Restrict results to one site, as a bare hostname ('reddit.com', 'news.ycombinator.com', " +
						"'forums.plex.tv', 'x.com'). Use this instead of naming the site in the query text: 'reddit kubernetes " +
						"plex' returns Reddit's homepage and its Wikipedia page, while site='reddit.com' with query 'kubernetes " +
						"plex' returns threads. site='x.com' finds the relevant X posts, articles and accounts across months, " +
						"where an X search lists only the newest posts.",
				},
			},
		},
		Handle: func(ctx context.Context, args map[string]any) (mcp.ToolResult, error) {
			query, _ := args["query"].(string)
			// Blank is missing: sent on, it fails upstream as a search error.
			query = strings.TrimSpace(query)
			if query == "" {
				return mcp.ToolResult{}, mcp.InvalidParams("missing required argument: query")
			}

			opts := domain.SearchOptions{Limit: defaultSearchLimit}
			if l, isNumber := args["limit"].(float64); isNumber && l >= 1 {
				opts.Limit = int(l)
			}
			if opts.Limit > maxResults {
				opts.Limit = maxResults
			}
			if tr, isString := args["time_range"].(string); isString && tr != "" {
				if !domain.ValidTimeRange(tr) {
					return mcp.ToolResult{}, mcp.InvalidParams("time_range must be one of: day, week, month, year")
				}
				opts.TimeRange = tr
			}
			if lang, isString := args["language"].(string); isString {
				opts.Language = lang
			}
			if site, isString := args["site"].(string); isString && site != "" {
				if !domain.ValidSiteFilter(site) {
					return mcp.ToolResult{}, mcp.InvalidParams("site must be a bare hostname, e.g. reddit.com")
				}
				opts.Site = site
			}

			// The searcher tags its audit lines with this id; it is returned in
			// _meta so the MCP completion line (and the caller) carry it too.
			queryID := observability.NewQueryID()
			ctx = observability.WithQueryID(ctx, queryID)

			start := time.Now()
			report, err := searcher.Search(ctx, query, opts)
			if metrics != nil {
				metrics.ObserveSearch(searcher.Name(), observability.StatusOf(err), observability.Reason(err),
					opts.Site != "", time.Since(start))
			}
			if err != nil {
				return mcp.ToolResult{}, err
			}

			text, err := json.Marshal(report.Results)
			if err != nil {
				return mcp.ToolResult{}, err
			}
			return mcp.ToolResult{
				Text: string(text),
				Meta: map[string]string{
					"query":    query,
					"query_id": queryID,
					"count":    strconv.Itoa(len(report.Results)),
					"searcher": searcher.Name(),
				},
			}, nil
		},
	}
}

func observe(metrics *observability.Metrics, engine, cache string, err error, start time.Time) {
	if metrics == nil {
		return
	}
	metrics.Observe(engine, mcpTenant, observability.StatusOf(err), observability.Reason(err), cache, time.Since(start))
}

func engineName(reg engine.Dispatcher, rawURL string) string {
	if e := reg.Resolve(rawURL); e != nil {
		return e.Name()
	}
	return "unknown"
}
