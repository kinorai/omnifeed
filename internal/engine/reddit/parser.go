package reddit

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/kinorai/omnifeed/internal/domain"
)

var (
	// wsNewlineRunRE matches a run of one or more newlines plus surrounding
	// horizontal whitespace. We use ReplaceAllStringFunc to clamp newline
	// count to [1, 2]: single \n stays \n, 2+ collapse to \n\n. This
	// preserves paragraph breaks and code fence boundaries while killing
	// blank-line spam.
	wsNewlineRunRE = regexp.MustCompile(`[ \t\f\v]*(?:\n[ \t\f\v]*)+`)
	wsHorizontalRE = regexp.MustCompile(`[ \t\f\v]{2,}`)

	// permalinkRE extracts the canonical /r/{sub}/comments/{id}[/{slug}] form.
	// [^/?#]+ excludes URL-control chars so we can't be tricked into
	// injecting query params via the slug.
	permalinkRE = regexp.MustCompile(`(/r/[^/]+/comments/[a-z0-9]+(?:/[^/?#]+)?)/?`)
)

// ParseThread decodes the 2-element listing array from .json and produces a
// Thread with all initial comments and gap markers.
func ParseThread(raw []byte, opts Options) (Thread, error) {
	var listings []rawListingWrap
	if err := json.Unmarshal(raw, &listings); err != nil {
		return Thread{}, err
	}
	if len(listings) < 2 {
		return Thread{}, fmt.Errorf("expected 2-element listing, got %d", len(listings))
	}
	if len(listings[0].Data.Children) == 0 {
		return Thread{}, fmt.Errorf("no post in first listing")
	}

	var post rawPost
	if err := json.Unmarshal(listings[0].Data.Children[0], &post); err != nil {
		return Thread{}, err
	}

	thread := Thread{
		Post: Post{
			ID:          post.Data.ID,
			Title:       post.Data.Title,
			Author:      post.Data.Author,
			Subreddit:   post.Data.Subreddit,
			Score:       post.Data.Score,
			UpvoteRatio: post.Data.UpvoteRatio,
			NumComments: post.Data.NumComments,
			Created:     int64(post.Data.CreatedUTC),
			URL:         post.Data.URL,
			Selftext:    cleanBody(post.Data.Selftext),
			Permalink:   post.Data.Permalink,
		},
	}

	comments, gaps := walkChildren(listings[1].Data.Children, opts)
	thread.Comments = comments
	thread.Gaps = gaps
	return thread, nil
}

// ParseMoreChildren parses the /api/morechildren response:
// { json: { errors: [...], data: { things: [...] } } }. returned lists the ID
// of every thing Reddit sent back, removed comments and "more" stubs included:
// those are the requested IDs this round filled. A non-empty errors array is
// Reddit refusing the round (e.g. RATELIMIT) behind an HTTP 200.
func ParseMoreChildren(raw []byte, opts Options) (comments []Comment, gaps []Gap, returned []string, err error) {
	var wrap struct {
		JSON struct {
			Errors []json.RawMessage `json:"errors"`
			Data   struct {
				Things []json.RawMessage `json:"things"`
			} `json:"data"`
		} `json:"json"`
	}
	if err := json.Unmarshal(raw, &wrap); err != nil {
		return nil, nil, nil, err
	}
	if len(wrap.JSON.Errors) > 0 {
		return nil, nil, nil, &domain.FetchError{Kind: domain.KindUpstreamError,
			Err: fmt.Errorf("morechildren: reddit returned errors: %s", wrap.JSON.Errors[0])}
	}
	for _, t := range wrap.JSON.Data.Things {
		var id struct {
			Data struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if json.Unmarshal(t, &id) == nil && id.Data.ID != "" {
			returned = append(returned, id.Data.ID)
		}
	}
	comments, gaps = walkChildren(wrap.JSON.Data.Things, opts)
	return comments, gaps, returned, nil
}

func walkChildren(children []json.RawMessage, opts Options) ([]Comment, []Gap) {
	var comments []Comment
	var gaps []Gap
	for _, c := range children {
		var k rawChildKind
		if err := json.Unmarshal(c, &k); err != nil {
			continue
		}
		switch k.Kind {
		case "t1":
			var ct rawComment
			if err := json.Unmarshal(c, &ct); err != nil {
				continue
			}
			// Skip deleted/removed — they're pure noise to LLM consumers.
			// Still recurse into replies in case the deleted parent has
			// live children worth keeping.
			if !isRemovedComment(ct.Data) {
				comments = append(comments, makeComment(ct.Data, opts))
			}
			if hasRepliesListing(ct.Data.Replies) {
				var sub rawListingWrap
				if err := json.Unmarshal(ct.Data.Replies, &sub); err == nil {
					subC, subG := walkChildren(sub.Data.Children, opts)
					comments = append(comments, subC...)
					gaps = append(gaps, subG...)
				}
			}
		case "more":
			var mr rawMore
			if err := json.Unmarshal(c, &mr); err != nil {
				continue
			}
			gaps = append(gaps, makeGap(mr.Data))
		}
	}
	return comments, gaps
}

// hasRepliesListing returns true when the raw `replies` field is a non-empty
// JSON object (Listing). Reddit emits `""` for comments with no replies.
func hasRepliesListing(raw json.RawMessage) bool {
	if len(raw) < 2 {
		return false
	}
	return raw[0] == '{'
}

func makeComment(d rawCommentData, opts Options) Comment {
	c := Comment{
		ID:       d.ID,
		ParentID: stripFullnamePrefix(d.ParentID),
		Author:   d.Author,
		Score:    d.Score,
		Body:     cleanBody(d.Body),
	}
	if opts.KeepDepth {
		depth := d.Depth
		c.Depth = &depth
	}
	if opts.KeepCreated {
		t := int64(d.CreatedUTC)
		c.Created = &t
	}
	return c
}

func makeGap(d rawMoreData) Gap {
	g := Gap{
		ParentID: stripFullnamePrefix(d.ParentID),
		Depth:    d.Depth,
	}
	if d.Count == 0 {
		g.Type = "continue"
	} else {
		g.Type = "more"
		g.Count = d.Count
		g.Children = d.Children
	}
	return g
}

// MergeExpanded folds newly-fetched comments/gaps into the existing thread,
// dedupes by ID, removes the child IDs Reddit sent back (returnedIDs, see
// ParseMoreChildren) from the gaps that triggered the fetch, and drops gaps
// that no longer carry any children. A requested ID Reddit did not send back
// stays in its gap: those replies are still missing.
func MergeExpanded(thread *Thread, newC []Comment, newG []Gap, returnedIDs []string, usedGapIdx []int) {
	seen := make(map[string]bool, len(thread.Comments)+len(newC))
	for _, c := range thread.Comments {
		seen[c.ID] = true
	}
	for _, c := range newC {
		if seen[c.ID] {
			continue
		}
		seen[c.ID] = true
		thread.Comments = append(thread.Comments, c)
	}

	fulfilled := make(map[string]bool, len(returnedIDs))
	for _, id := range returnedIDs {
		fulfilled[id] = true
	}
	// owner maps each returned ID to the gap it came from, and filled counts
	// what each gap got back: its children, then their replies below.
	owner := make(map[string]int, len(returnedIDs))
	filled := make(map[int]int, len(usedGapIdx))
	for _, idx := range usedGapIdx {
		if idx >= len(thread.Gaps) {
			continue
		}
		remaining := thread.Gaps[idx].Children[:0]
		for _, child := range thread.Gaps[idx].Children {
			if !fulfilled[child] {
				remaining = append(remaining, child)
				continue
			}
			owner[child] = idx
			filled[idx]++
		}
		thread.Gaps[idx].Children = remaining
	}
	// A returned child brings its own replies, and new gaps with their own
	// count: the gap's Count covered both. Reddit lists parents first.
	for _, c := range newC {
		if _, ok := owner[c.ID]; ok {
			continue
		}
		if idx, ok := owner[c.ParentID]; ok {
			owner[c.ID] = idx
			filled[idx]++
		}
	}
	for _, g := range newG {
		if idx, ok := owner[g.ParentID]; ok {
			filled[idx] += g.Count
		}
	}
	// Count is Reddit's figure for the branch, which can exceed the listed
	// children: lower it by what was filled, never below what is left.
	for idx, n := range filled {
		g := &thread.Gaps[idx]
		g.Count = max(g.Count-n, len(g.Children))
	}

	keep := thread.Gaps[:0]
	for _, g := range thread.Gaps {
		if g.Type == "more" && len(g.Children) == 0 {
			continue
		}
		keep = append(keep, g)
	}
	thread.Gaps = keep

	thread.Gaps = append(thread.Gaps, newG...)
}

// capComments keeps at most n comments (0 = unlimited), selected breadth-first:
// every top-level comment (up to n) first, then their direct replies, then the
// next depth, and so on. A pre-order prefix cut (the old behavior) spent the
// budget on the first branches' deep tails — measured on big threads,
// max_comments=150 at depth 6 kept only 3-10 top-level comments. Depth comes from
// the parent chain, not list position, so expansion comments appended at the
// tail are ranked by their real depth and kept only once their parent is kept.
// A comment whose parent is neither the post nor an emitted comment (a skipped
// deleted parent) counts as top-level, so it is never dropped as an orphan.
// Survivors keep their original order.
func capComments(t *Thread, n int) {
	if n <= 0 || len(t.Comments) <= n {
		return
	}
	parent := make(map[string]string, len(t.Comments))
	for _, c := range t.Comments {
		parent[c.ID] = c.ParentID
	}
	depth := make(map[string]int, len(t.Comments))
	var depthOf func(id string) int
	depthOf = func(id string) int {
		if d, ok := depth[id]; ok {
			return d
		}
		depth[id] = 0 // provisional: a malformed parent cycle ends here
		d := 0
		if p := parent[id]; p != id {
			if _, emitted := parent[p]; emitted {
				d = depthOf(p) + 1
			}
		}
		depth[id] = d
		return d
	}
	var byDepth [][]string
	for _, c := range t.Comments {
		d := depthOf(c.ID)
		for len(byDepth) <= d {
			byDepth = append(byDepth, nil)
		}
		byDepth[d] = append(byDepth[d], c.ID)
	}
	kept := make(map[string]bool, n)
	for _, ids := range byDepth {
		for _, id := range ids {
			if len(kept) >= n {
				break
			}
			kept[id] = true
		}
	}
	filtered := t.Comments[:0]
	for _, c := range t.Comments {
		if kept[c.ID] {
			filtered = append(filtered, c)
		}
	}
	t.Comments = filtered
}

// annotateTotals writes the thread totals into the post header once the caps
// have run. fetched is the comment count after fetch + expansion, before caps.
func annotateTotals(t *Thread, fetched int) {
	total := t.Post.NumComments
	returned := len(t.Comments)
	hidden := 0
	for _, g := range t.Gaps {
		hidden += g.Count
	}
	truncated := returned < fetched || len(t.Gaps) > 0
	t.Post.TotalComments = &total
	t.Post.ReturnedComments = &returned
	t.Post.HiddenMore = &hidden
	t.Post.Truncated = &truncated
}

// capTopLevel keeps only the first n top-level comment threads (in Reddit's sort
// order) and every reply beneath them, dropping the rest (0 = unlimited). A
// comment is top-level when its parent is the post itself. Comments whose parent
// chain can't be resolved to a top-level root (e.g. a deleted parent was skipped
// during parsing) are kept rather than risk dropping live content.
func capTopLevel(t *Thread, n int) {
	if n <= 0 {
		return
	}
	postID := t.Post.ID
	parent := make(map[string]string, len(t.Comments))
	for _, c := range t.Comments {
		parent[c.ID] = c.ParentID
	}

	kept := make(map[string]bool)
	roots := 0
	for _, c := range t.Comments {
		if c.ParentID == postID {
			if roots < n {
				kept[c.ID] = true
			}
			roots++
		}
	}
	if roots <= n {
		return // fewer top-level threads than the cap — nothing to drop
	}

	// rootKept walks up to the top-level ancestor and reports whether it
	// survived the cut. A broken chain (parent absent) or a cycle keeps the
	// comment.
	rootKept := func(id string) bool {
		cur := id
		for hops := 0; hops <= len(t.Comments); hops++ {
			p, ok := parent[cur]
			if !ok {
				return true
			}
			if p == postID {
				return kept[cur]
			}
			cur = p
		}
		return true
	}

	filtered := t.Comments[:0]
	for _, c := range t.Comments {
		if rootKept(c.ID) {
			filtered = append(filtered, c)
		}
	}
	t.Comments = filtered
}

func stripFullnamePrefix(s string) string {
	if strings.HasPrefix(s, kindCommentPrefix) || strings.HasPrefix(s, kindPostPrefix) {
		return s[3:]
	}
	return s
}

// isRemovedComment returns true for placeholder rows where the author was
// scrubbed and the body is one of Reddit's standard removal markers. These
// rows have no content for an LLM and burn ~30 tokens each.
func isRemovedComment(d rawCommentData) bool {
	if d.Author != "[deleted]" && d.Author != "" {
		return false
	}
	switch d.Body {
	case "", "[removed]", "[deleted]", "[ Removed by Reddit ]":
		return true
	}
	return false
}

// cleanBody normalizes Reddit body whitespace for token efficiency without
// destroying markdown structure: collapses horizontal whitespace, clamps
// newline runs to 1 (single source) or 2 (paragraph break), and trims.
func cleanBody(s string) string {
	if s == "" {
		return s
	}
	s = wsHorizontalRE.ReplaceAllString(s, " ")
	s = wsNewlineRunRE.ReplaceAllStringFunc(s, func(match string) string {
		if strings.Count(match, "\n") >= 2 {
			return "\n\n"
		}
		return "\n"
	})
	return strings.TrimSpace(s)
}

// NormalizePermalink converts any reddit.com URL into the canonical
// /r/{sub}/comments/{id}[/{slug}] permalink fragment (no trailing slash, no
// .json suffix).
func NormalizePermalink(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	path := strings.TrimSuffix(u.Path, "/")
	path = strings.TrimSuffix(path, ".json")
	m := permalinkRE.FindStringSubmatch(path)
	if len(m) < 2 {
		return "", fmt.Errorf("not a comments URL: %s", rawURL)
	}
	return m[1], nil
}

// listingRE matches a subreddit listing path — /r/{sub} optionally followed by a
// sort — and nothing deeper. It deliberately does NOT match /r/{sub}/comments/…
// (a thread), /r/{sub}/s/… (a share link), /r/{sub}/wiki/…, or /user/…; those
// keep falling through to the comments path or the generic fallback.
// listingRE matches a subreddit listing path after the trailing slash and any
// `.json` suffix are stripped. The sub capture excludes `/?#` (like permalinkRE)
// so an injected query/fragment can't slip into the fetch URL, and the sort
// alternation lists only the real subreddit sorts — `best` is a site-wide feed,
// not a subreddit sort, so /r/sub/best falls through to the generic engine.
var listingRE = regexp.MustCompile(`(?i)^/r/([^/?#]+)(?:/(hot|new|top|rising|controversial))?$`)

// listingTimeWindows is the set of values Reddit accepts for the `t` query
// param on top/controversial listings. Anything else is dropped rather than
// forwarded, so a junk `t` can't turn into a Reddit 400.
var listingTimeWindows = map[string]bool{
	"hour": true, "day": true, "week": true, "month": true, "year": true, "all": true,
}

// timeWindowSorts are the two sorts Reddit actually applies `t` to. On hot, new,
// and rising the param is silently ignored upstream, so we drop it there rather
// than echo a window that never shaped the results.
var timeWindowSorts = map[string]bool{"top": true, "controversial": true}

// Bounds for a listing's `limit`. listingLimit is the default when the URL asks
// for none — Reddit's own page size; a listing carries no comment trees, so it
// stays small and bounded regardless of the (comment-oriented) FetchLimit knob.
// maxListingLimit is Reddit's ceiling for the param.
const (
	listingLimit    = 25
	maxListingLimit = 100
)

// ListingRequest is a parsed subreddit listing URL: which subreddit and sort the
// path names, plus the two query params Reddit honors on listings.
type ListingRequest struct {
	Sub  string
	Sort string
	// T is Reddit's time window (hour|day|week|month|year|all), set only for the
	// sorts Reddit applies it to (top, controversial). Empty when the URL omits
	// it, names a bogus value, or pairs it with a sort that ignores it.
	T string
	// Limit is the number of posts to fetch, always within [1,maxListingLimit]:
	// listingLimit when the URL asks for none, otherwise its clamped value.
	Limit int
}

// ParseListingURL extracts the subreddit, sort, and listing query params from a
// subreddit listing URL. Sort defaults to "hot" (Reddit's default view) when the
// path omits it. ok is false for any reddit.com URL that isn't a bare subreddit
// listing.
func ParseListingURL(rawURL string) (ListingRequest, bool) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ListingRequest{}, false
	}
	// Strip a trailing slash and an optional `.json` suffix — people paste both
	// `/r/go` and `/r/go.json` — mirroring NormalizePermalink's handling so the
	// listing path doesn't capture `.json` into the subreddit name.
	path := strings.TrimSuffix(u.Path, "/")
	path = strings.TrimSuffix(path, ".json")
	m := listingRE.FindStringSubmatch(path)
	if m == nil {
		return ListingRequest{}, false
	}
	sort := strings.ToLower(m[2])
	if sort == "" {
		sort = "hot"
	}

	// Only the path decides whether this is a listing; the query merely refines
	// the fetch, so an unparsable or bogus param is ignored, never fatal.
	q := u.Query()
	req := ListingRequest{Sub: m[1], Sort: sort, Limit: listingLimit}
	if t := strings.ToLower(q.Get("t")); listingTimeWindows[t] && timeWindowSorts[sort] {
		req.T = t
	}
	if n, cerr := strconv.Atoi(q.Get("limit")); cerr == nil && n > 0 {
		req.Limit = min(n, maxListingLimit)
	}
	return req, true
}

// ParseSubredditListing decodes a subreddit listing (.json) — a single Listing
// whose children are t3 posts — into a slice of Posts (no comment trees).
func ParseSubredditListing(raw []byte) ([]Post, error) {
	var wrap rawListingWrap
	if err := json.Unmarshal(raw, &wrap); err != nil {
		return nil, err
	}
	posts := make([]Post, 0, len(wrap.Data.Children))
	for _, c := range wrap.Data.Children {
		var p rawPost
		if err := json.Unmarshal(c, &p); err != nil || p.Kind != "t3" {
			continue
		}
		posts = append(posts, Post{
			ID:          p.Data.ID,
			Title:       p.Data.Title,
			Author:      p.Data.Author,
			Subreddit:   p.Data.Subreddit,
			Score:       p.Data.Score,
			UpvoteRatio: p.Data.UpvoteRatio,
			NumComments: p.Data.NumComments,
			Created:     int64(p.Data.CreatedUTC),
			URL:         p.Data.URL,
			Selftext:    cleanBody(p.Data.Selftext),
			Permalink:   p.Data.Permalink,
		})
	}
	return posts, nil
}

// shareRE matches Reddit share links: /r/{sub}/s/{code}. They 301-redirect to
// the canonical /comments/ permalink and must be resolved before fetching.
var shareRE = regexp.MustCompile(`(?i)^/r/[^/]+/s/[A-Za-z0-9_-]+/?$`)

// IsShareURL reports whether rawURL is a Reddit share link needing resolution.
func IsShareURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	return shareRE.MatchString(u.Path)
}
