package hackernews

import (
	"fmt"
	"slices"
	"testing"
)

func TestCleanHTML(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"plain text", "plain text"},
		{"<p>one<p>two", "one\n\ntwo"},
		{"a &amp; b &lt;c&gt;", "a & b <c>"},
		{`see <a href="https://x.com" rel="nofollow">https://x.com</a>`, "see https://x.com"},
		{"line1<p><p><p>line2", "line1\n\nline2"},
		// Code blocks must survive as Markdown fences (entity-encoded chars decoded inside).
		{"<pre><code>x := 1</code></pre>", "```\nx := 1\n```"},
		{"<pre><code>if a &gt; b {}</code></pre>", "```\nif a > b {}\n```"},
	}
	for _, tc := range cases {
		if got := cleanHTML(tc.in); got != tc.want {
			t.Errorf("cleanHTML(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// HN anchors must keep their real target: Algolia's comment HTML shortens long
// URLs in the visible text, so stripping the tag alone produced dead links.
// Inputs are the shapes Algolia actually returns (entity-encoded "/" as &#x2F;,
// rel="nofollow", <p> with no closing tag).
func TestCleanHTMLLinks(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{
			name: "shortened link keeps the full href",
			in:   `Report: <a href="https:&#x2F;&#x2F;www-cdn.anthropic.com&#x2F;fc1b44717c85dc068bc6ba50242199f4c1a1a7f4.pdf" rel="nofollow">https:&#x2F;&#x2F;www-cdn.anthropic.com&#x2F;fc1b44717c85dc068bc6ba50242199...</a>`,
			want: "Report: https://www-cdn.anthropic.com/fc1b44717c85dc068bc6ba50242199f4c1a1a7f4.pdf",
		},
		{
			name: "unicode ellipsis shortening",
			in:   `<a href="https:&#x2F;&#x2F;example.com&#x2F;a&#x2F;very&#x2F;long&#x2F;path">example.com&#x2F;a&#x2F;very…</a>`,
			want: "https://example.com/a/very/long/path",
		},
		{
			name: "custom text ending in an ellipsis stays a markdown link",
			in:   `<a href="https:&#x2F;&#x2F;example.com&#x2F;post" rel="nofollow">Continue reading…</a> or <a href="https:&#x2F;&#x2F;example.com&#x2F;more">more...</a>`,
			want: "[Continue reading…](https://example.com/post) or [more...](https://example.com/more)",
		},
		{
			name: "short link where text equals href",
			in:   `see <a href="https:&#x2F;&#x2F;go.dev&#x2F;doc" rel="nofollow">https:&#x2F;&#x2F;go.dev&#x2F;doc</a> first`,
			want: "see https://go.dev/doc first",
		},
		{
			name: "text is a prefix of the href",
			in:   `<a href="https:&#x2F;&#x2F;go.dev&#x2F;doc&#x2F;faq" rel="nofollow">https:&#x2F;&#x2F;go.dev&#x2F;doc</a>`,
			want: "https://go.dev/doc/faq",
		},
		{
			name: "custom text becomes a markdown link",
			in:   `read <a href="https:&#x2F;&#x2F;go.dev&#x2F;blog" rel="nofollow">the Go blog</a>.`,
			want: "read [the Go blog](https://go.dev/blog).",
		},
		{
			name: "href entities decoded exactly once",
			in:   `<a href="https:&#x2F;&#x2F;www.google.com&#x2F;search?q=a&amp;hl=en&amp;x=a%26b&amp;amp" rel="nofollow">https:&#x2F;&#x2F;www.google.com&#x2F;search?q=a&amp;hl=en&amp;x=a%26b&amp;amp</a>`,
			want: "https://www.google.com/search?q=a&hl=en&x=a%26b&amp",
		},
		{
			name: "multiple links in one comment",
			in:   `<p>A: <a href="https:&#x2F;&#x2F;a.example&#x2F;one&#x2F;two&#x2F;three" rel="nofollow">https:&#x2F;&#x2F;a.example&#x2F;one&#x2F;tw...</a><p>B: <a href="https:&#x2F;&#x2F;b.example" rel="nofollow">https:&#x2F;&#x2F;b.example</a> and <a href="https:&#x2F;&#x2F;c.example&#x2F;x">this</a>`,
			want: "A: https://a.example/one/two/three\n\nB: https://b.example and [this](https://c.example/x)",
		},
		{
			name: "link inside italics",
			in:   `<i>see <a href="https:&#x2F;&#x2F;example.com&#x2F;long&#x2F;path&#x2F;here" rel="nofollow">https:&#x2F;&#x2F;example.com&#x2F;long&#x2F;pa...</a></i>`,
			want: "see https://example.com/long/path/here",
		},
		{
			name: "italics inside custom link text",
			in:   `<a href="https:&#x2F;&#x2F;example.com&#x2F;x"><i>the paper</i></a>`,
			want: "[the paper](https://example.com/x)",
		},
		{
			name: "link text with entities compared decoded",
			in:   `<a href="https:&#x2F;&#x2F;example.com&#x2F;?a=1&amp;b=2">https:&#x2F;&#x2F;example.com&#x2F;?a=1&amp;b=2</a>`,
			want: "https://example.com/?a=1&b=2",
		},
		{
			name: "anchor without href keeps its text",
			in:   `<a name="x">anchor</a> text`,
			want: "anchor text",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := cleanHTML(tc.in); got != tc.want {
				t.Errorf("cleanHTML(%q)\n got %q\nwant %q", tc.in, got, tc.want)
			}
		})
	}
}

// The story's own text (Ask HN / Show HN) goes through the same path.
func TestParseThreadStoryTextLinks(t *testing.T) {
	raw := []byte(`{"id":1,"type":"story","title":"Ask HN: x","author":"op","created_at_i":1,
		"text":"<p>Context: <a href=\"https:&#x2F;&#x2F;www-cdn.anthropic.com&#x2F;fc1b44717c85dc068bc6ba50242199f4c1a1a7f4.pdf\" rel=\"nofollow\">https:&#x2F;&#x2F;www-cdn.anthropic.com&#x2F;fc1b44717c85dc068bc6ba50242199...</a>",
		"children":[{"id":2,"type":"comment","author":"a","created_at_i":2,
			"text":"Also <a href=\"https:&#x2F;&#x2F;go.dev&#x2F;blog\" rel=\"nofollow\">this post</a>","children":[]}]}`)
	th, err := parseThread(raw)
	if err != nil {
		t.Fatal(err)
	}
	if want := "Context: https://www-cdn.anthropic.com/fc1b44717c85dc068bc6ba50242199f4c1a1a7f4.pdf"; th.Story.Text != want {
		t.Errorf("story text = %q, want %q", th.Story.Text, want)
	}
	if len(th.Comments) != 1 || th.Comments[0].Body != "Also [this post](https://go.dev/blog)" {
		t.Errorf("comments = %+v", th.Comments)
	}
}

// flattenComments must produce a pre-order, parent_id-linked list and skip
// deleted nodes while preserving their subtree's structure.
func TestFlattenComments(t *testing.T) {
	tree := []algoliaItem{
		{ID: 2, Author: "alice", Text: "a", Children: []algoliaItem{
			{ID: 3, Author: "bob", Text: "b"},
		}},
		{ID: 4, Author: "", Text: "", Children: []algoliaItem{ // deleted
			{ID: 5, Author: "carol", Text: "c"},
		}},
	}
	var out []Comment
	flattenComments(tree, 1, &out)

	if len(out) != 3 {
		t.Fatalf("got %d comments, want 3 (deleted #4 skipped): %+v", len(out), out)
	}
	want := []struct{ id, parent int }{{2, 1}, {3, 2}, {5, 4}}
	for i, w := range want {
		if out[i].ID != w.id || out[i].ParentID != w.parent {
			t.Errorf("out[%d] = (id %d, parent %d), want (id %d, parent %d)", i, out[i].ID, out[i].ParentID, w.id, w.parent)
		}
	}
}

// megaThreadSizes is the top-level subtree-size profile measured on real HN
// megathreads (item 49372583: 105, 55, 16, 13, 12, 11, 10, 6, … over 62
// top-level threads) — the shape the per-subtree cap exists for.
var megaThreadSizes = []int{105, 55, 16, 13, 12, 11, 10, 6}

// node is a synthetic comment tree node used to build a mega-thread fixture.
type node struct {
	id   int
	kids []*node
}

// buildBranch returns a branch of exactly n nodes, filled breadth-first with up
// to 2 replies per comment. Breadth-first fill means pre-order (document order)
// and breadth-first selection pick different comments, so a test can tell the
// two apart.
func buildBranch(nextID *int, n int) *node {
	root := &node{id: *nextID}
	*nextID++
	queue := []*node{root}
	for created := 1; created < n; {
		parent := queue[0]
		queue = queue[1:]
		for i := 0; i < 2 && created < n; i++ {
			kid := &node{id: *nextID}
			*nextID++
			parent.kids = append(parent.kids, kid)
			queue = append(queue, kid)
			created++
		}
	}
	return root
}

func (n *node) item() algoliaItem {
	it := algoliaItem{ID: n.id, Author: fmt.Sprintf("u%d", n.id), Text: fmt.Sprintf("comment %d", n.id)}
	for _, k := range n.kids {
		it.Children = append(it.Children, k.item())
	}
	return it
}

// megaThread returns a Thread whose top-level subtrees have the given sizes.
func megaThread(sizes []int) Thread {
	nextID := 2 // 1 is the story
	children := make([]algoliaItem, 0, len(sizes))
	for _, size := range sizes {
		children = append(children, buildBranch(&nextID, size).item())
	}
	var comments []Comment
	flattenComments(children, 1, &comments)
	return Thread{Story: Item{ID: 1, Title: "megathread"}, Comments: comments}
}

// bfsOrder returns the comment ids of one subtree in breadth-first order.
func bfsOrder(comments []Comment, root int) []int {
	idx := indexSubtrees(comments)
	maxDepth := 0
	for _, d := range idx.depth {
		if d > maxDepth {
			maxDepth = d
		}
	}
	var out []int
	for d := 0; d <= maxDepth; d++ {
		for _, c := range comments {
			if idx.root[c.ID] == root && idx.depth[c.ID] == d {
				out = append(out, c.ID)
			}
		}
	}
	return out
}

// capPerSubtree on a real mega-thread shape must keep min(size, cap) comments in
// every top-level thread, pick them breadth-first, and leave document order and
// parent links intact.
func TestCapPerSubtree(t *testing.T) {
	const perSubtree = 12
	full := megaThread(megaThreadSizes)
	if got, want := len(full.Comments), 228; got != want { // sum(megaThreadSizes)
		t.Fatalf("fixture has %d comments, want %d", got, want)
	}
	fullOrder := make([]int, len(full.Comments))
	for i, c := range full.Comments {
		fullOrder[i] = c.ID
	}

	capped := megaThread(megaThreadSizes)
	capPerSubtree(&capped, perSubtree)

	// 12+12+12+12+12+11+10+6 = 87
	wantTotal := 0
	for _, size := range megaThreadSizes {
		wantTotal += min(size, perSubtree)
	}
	if len(capped.Comments) != wantTotal {
		t.Errorf("kept %d comments, want %d", len(capped.Comments), wantTotal)
	}

	// Document order is unchanged: the kept ids are a subsequence of the full list.
	next := 0
	for _, c := range capped.Comments {
		for next < len(fullOrder) && fullOrder[next] != c.ID {
			next++
		}
		if next == len(fullOrder) {
			t.Fatalf("comment %d out of document order", c.ID)
		}
		next++
	}

	// Per-subtree counts, and the kept set is exactly the breadth-first prefix.
	idx := indexSubtrees(capped.Comments)
	perRoot := map[int][]int{}
	for _, c := range capped.Comments {
		r := idx.root[c.ID]
		perRoot[r] = append(perRoot[r], c.ID)
	}
	if len(perRoot) != len(megaThreadSizes) {
		t.Errorf("kept %d top-level threads, want %d", len(perRoot), len(megaThreadSizes))
	}
	fullIdx := indexSubtrees(full.Comments)
	var fullRoots []int
	for _, c := range full.Comments {
		if fullIdx.root[c.ID] == c.ID {
			fullRoots = append(fullRoots, c.ID)
		}
	}
	for i, size := range megaThreadSizes {
		root := fullRoots[i]
		want := bfsOrder(full.Comments, root)[:min(size, perSubtree)]
		got := perRoot[root]
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("subtree %d (size %d): kept %v, want breadth-first prefix %v", root, size, got, want)
		}
	}

	// No orphans: every kept comment's parent is kept, or is a subtree root's
	// parent (the story).
	present := map[int]bool{}
	for _, c := range capped.Comments {
		present[c.ID] = true
	}
	for _, c := range capped.Comments {
		if c.ParentID != 1 && !present[c.ParentID] {
			t.Errorf("comment %d kept but its parent %d was dropped", c.ID, c.ParentID)
		}
	}
}

// capPerSubtree(0) is unlimited, and a cap above every subtree size is a no-op.
func TestCapPerSubtreeNoop(t *testing.T) {
	for _, n := range []int{0, 1000} {
		th := megaThread(megaThreadSizes)
		capPerSubtree(&th, n)
		if len(th.Comments) != 228 {
			t.Errorf("capPerSubtree(%d) kept %d comments, want 228 (no-op)", n, len(th.Comments))
		}
	}
}

// capTopLevel keeps the first n top-level threads whole and drops the rest.
func TestCapTopLevel(t *testing.T) {
	th := megaThread(megaThreadSizes)
	capTopLevel(&th, 3)
	want := megaThreadSizes[0] + megaThreadSizes[1] + megaThreadSizes[2] // 176
	if len(th.Comments) != want {
		t.Fatalf("kept %d comments, want %d", len(th.Comments), want)
	}

	// 0 and an oversized cap are both no-ops.
	for _, n := range []int{0, 100} {
		all := megaThread(megaThreadSizes)
		capTopLevel(&all, n)
		if len(all.Comments) != 228 {
			t.Errorf("capTopLevel(%d) kept %d comments, want 228 (no-op)", n, len(all.Comments))
		}
	}
}

// capComments truncates the flat list, preserving order.
func TestCapComments(t *testing.T) {
	th := megaThread(megaThreadSizes)
	capComments(&th, 40)
	if len(th.Comments) != 40 {
		t.Fatalf("kept %d comments, want 40", len(th.Comments))
	}
	if th.Comments[0].ID != 2 {
		t.Errorf("first comment id = %d, want 2 (order preserved)", th.Comments[0].ID)
	}
}

// A live reply under a skipped deleted parent becomes its own top-level subtree
// (its parent was never emitted), so the caps never drop it as an orphan.
func TestCapsKeepRepliesUnderDeletedParent(t *testing.T) {
	tree := []algoliaItem{
		{ID: 2, Author: "alice", Text: "a", Children: []algoliaItem{{ID: 3, Author: "bob", Text: "b"}}},
		{ID: 4, Children: []algoliaItem{{ID: 5, Author: "carol", Text: "c"}}}, // deleted parent
	}
	var comments []Comment
	flattenComments(tree, 1, &comments)
	th := Thread{Story: Item{ID: 1}, Comments: comments}

	idx := indexSubtrees(th.Comments)
	if idx.root[5] != 5 || idx.depth[5] != 0 {
		t.Fatalf("comment 5 root/depth = %d/%d, want 5/0", idx.root[5], idx.depth[5])
	}
	capPerSubtree(&th, 1)
	if len(th.Comments) != 2 { // #2 (root of its branch) and #5 (its own root)
		t.Fatalf("kept %d comments, want 2: %+v", len(th.Comments), th.Comments)
	}
}

// capComments must cut breadth-first across the whole thread: with a deep first
// branch and many later top-level threads, a pre-order prefix would keep the
// first branch's tail and drop the later threads. Breadth-first keeps every
// top-level comment, fills the remaining budget one depth at a time, never keeps
// a reply without its parent, and preserves document order.
func TestCapCommentsBreadthFirst(t *testing.T) {
	// Branch 1: a 60-deep chain (ids 2..61). Then 20 single-comment top-level
	// threads (ids 62..81), the first five of which have one reply each.
	chain := algoliaItem{ID: 61, Author: "u61", Text: "leaf"}
	for id := 60; id >= 2; id-- {
		chain = algoliaItem{ID: id, Author: fmt.Sprintf("u%d", id), Text: "x", Children: []algoliaItem{chain}}
	}
	tree := []algoliaItem{chain}
	nextReply := 1000
	for id := 62; id <= 81; id++ {
		it := algoliaItem{ID: id, Author: fmt.Sprintf("u%d", id), Text: "top"}
		if id < 67 {
			it.Children = []algoliaItem{{ID: nextReply, Author: "r", Text: "reply"}}
			nextReply++
		}
		tree = append(tree, it)
	}
	var comments []Comment
	flattenComments(tree, 1, &comments)
	th := Thread{Story: Item{ID: 1}, Comments: comments}
	original := slices.Clone(th.Comments)

	const n = 25 // 21 top-level + 4 depth-1 comments
	capComments(&th, n)
	if len(th.Comments) != n {
		t.Fatalf("kept %d comments, want %d", len(th.Comments), n)
	}
	kept := map[int]bool{}
	topLevel := 0
	for _, c := range th.Comments {
		kept[c.ID] = true
		if c.ParentID == 1 {
			topLevel++
		}
	}
	if topLevel != 21 {
		t.Errorf("kept %d top-level comments, want all 21", topLevel)
	}
	for _, c := range th.Comments {
		if c.ParentID != 1 && !kept[c.ParentID] {
			t.Errorf("comment %d kept without its parent %d", c.ID, c.ParentID)
		}
	}
	// Depth 1 is filled in document order: the chain's #3 first, then the
	// replies under #62, #63, #64; the 60-deep tail beyond depth 1 is cut.
	for _, id := range []int{3, 1000, 1001, 1002} {
		if !kept[id] {
			t.Errorf("depth-1 comment %d dropped, want kept", id)
		}
	}
	if kept[4] || kept[1003] {
		t.Errorf("kept #4 (depth 2) or #1003 (5th depth-1 reply) beyond the budget")
	}
	// Survivors keep their original relative order.
	pos := map[int]int{}
	for i, c := range original {
		pos[c.ID] = i
	}
	for i := 1; i < len(th.Comments); i++ {
		if pos[th.Comments[i-1].ID] > pos[th.Comments[i].ID] {
			t.Fatalf("order changed at %d: %d before %d", i, th.Comments[i-1].ID, th.Comments[i].ID)
		}
	}
}

// commentCeiling: 0 means the default; an explicit value is honored up to the
// absolute cap, including values above the default.
func TestCommentCeiling(t *testing.T) {
	for _, tc := range []struct{ in, want int }{
		{0, DefaultThreadComments},
		{-1, DefaultThreadComments},
		{40, 40},
		{1000, 1000},
		{AbsoluteMaxThreadComments, AbsoluteMaxThreadComments},
		{99999, AbsoluteMaxThreadComments},
	} {
		if got := commentCeiling(tc.in); got != tc.want {
			t.Errorf("commentCeiling(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}
