// Package searxng implements domain.Searcher against a SearXNG instance's
// JSON API (GET /search?format=json). The instance must list `json` under
// `search.formats` in its settings.yml or every query returns 403.
package searxng

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kinorai/omnifeed/internal/domain"
	"github.com/kinorai/omnifeed/internal/httpx"
	"github.com/kinorai/omnifeed/internal/observability"
)

// maxResponseBytes caps how much of the SearXNG response is read; a JSON
// result page is a few hundred KB at most, so 10MB is a generous safety net.
const maxResponseBytes = 10 << 20

// defaultMaxWait bounds time spent queued in the pacing limiter when the caller
// does not set Config.MaxWait. Generous enough to absorb a few queries at a
// realistic delay, short enough that a caller learns it is being throttled
// instead of hanging.
const defaultMaxWait = 15 * time.Second

// Config configures the Searcher.
type Config struct {
	Endpoint string // base URL of the SearXNG instance, e.g. http://searxng:8080
	Client   *httpx.Client
	Logger   *slog.Logger
	// Metrics, when non-nil, receives per-search unresponsive-engine counts
	// (omnifeed_searxng_unresponsive_engines_total).
	Metrics *observability.Metrics
	// SiteEngines restricts which SearXNG engines run when the caller passes a
	// Site filter. SearXNG forwards `site:` to the engines rather than applying
	// it itself, and engines differ wildly in what they do with it: some honour
	// it, some ignore the operator and answer with unrelated pages, and some
	// return nothing at all for any `site:` query. On a pool with the last kind
	// in it, a site-scoped search is answered by whichever engines are left,
	// with the ignorers' noise ranking high because nothing corroborates it.
	// Listing the engines that implement the operator keeps the filter
	// meaningful. Empty (the default) queries the whole pool, as before.
	SiteEngines []string
	// CriticalEngines are the engines whose absence makes a search Degraded
	// (see domain.SearchReport): when one of them was asked and either failed
	// openly (unresponsive_engines) or contributed no rows, the search still
	// succeeds, but the report says it ran without that engine so a caller
	// with a backup can top it up. On this deployment that is `google cse`:
	// the rest of the pool answers when it is rate limited, with visibly
	// weaker results. "Asked" accounts for SiteEngines only: an engine SearXNG
	// skips for a filter it does not support (time_range, language) reads as
	// missing too. Empty (the default) never reports a search degraded.
	CriticalEngines []string
	// Limiter, when non-nil, paces queries to the SearXNG instance. It exists
	// for the ENGINES behind SearXNG, not for SearXNG itself: SearXNG fans one
	// query out to every enabled engine, so each engine sees exactly this
	// searcher's query rate, and an engine that decides the rate is bot-like
	// suspends itself (or gets CAPTCHA'd) for the whole pool's benefit. Nil
	// keeps the previous unpaced behaviour.
	Limiter httpx.Limiter
	// MaxWait caps how long a query may sit in the Limiter before it gives up.
	// Ignored when Limiter is nil. Defaults to defaultMaxWait.
	MaxWait time.Duration
	// Audit selects the per-search audit log: "off" (default), "summary" or
	// "full". See config.Config.SearchAudit for why this is its own setting
	// rather than a log level.
	Audit string
}

// Searcher queries a SearXNG instance and reshapes results into the canonical
// domain.SearchResult.
type Searcher struct {
	searchURL   string
	client      *httpx.Client
	logger      *slog.Logger
	metrics     *observability.Metrics
	siteEngines string // pre-joined for the `engines` param; empty = all engines
	// criticalEngines and criticalSiteEngines feed degradation: a site-scoped
	// search only asks the site engines, so a critical engine outside that set
	// is not missing, it was never asked. Both are fixed at New.
	criticalEngines     []string
	criticalSiteEngines []string
	limiter             httpx.Limiter
	maxWait             time.Duration
	audit               string
	// configURL/configClient serve InitEngineMetrics' GET /config; the
	// init* fields bound its retries (tests shrink them).
	configURL      string
	configClient   *httpx.Client
	initBackoff    time.Duration
	initMaxBackoff time.Duration
	initBudget     time.Duration
	// seenEngines is the engine pool as learned from SearXNG's own responses —
	// the set an engine must be in before a search it sat out can be counted
	// against it. There is no list of enabled engines in the JSON API, and the
	// set is bounded by the instance's configuration.
	seenEngines sync.Map // engine name → struct{}
}

// New returns a Searcher wired with the given config.
func New(cfg Config) *Searcher {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.MaxWait <= 0 {
		cfg.MaxWait = defaultMaxWait
	}
	s := &Searcher{
		searchURL:           strings.TrimRight(cfg.Endpoint, "/") + "/search",
		client:              cfg.Client.WithUpstream("searxng", "search"),
		logger:              cfg.Logger,
		metrics:             cfg.Metrics,
		siteEngines:         strings.Join(cfg.SiteEngines, ","),
		criticalEngines:     cfg.CriticalEngines,
		criticalSiteEngines: criticalAmong(cfg.CriticalEngines, cfg.SiteEngines),
		limiter:             cfg.Limiter,
		maxWait:             cfg.MaxWait,
		audit:               cfg.Audit,
		configURL:           strings.TrimRight(cfg.Endpoint, "/") + "/config",
		configClient:        cfg.Client.WithUpstream("searxng", "config"),
		initBackoff:         initBackoff,
		initMaxBackoff:      initMaxBackoff,
		initBudget:          initBudget,
	}
	// The site engines are known now, with no round-trip: their series start
	// at zero before the first search. The rest of the pool follows from
	// InitEngineMetrics, which the caller runs in the background.
	s.initEngineMetrics(cfg.SiteEngines)
	return s
}

// Name returns the searcher identifier ("searxng").
func (*Searcher) Name() string { return "searxng" }

// --- SearXNG wire types ---

type searchResponse struct {
	Results []searchHit `json:"results"`
	// UnresponsiveEngines is SearXNG's per-query failure report, emitted on the
	// HTTP 200 path as [[engine_name, message], …] — message is e.g.
	// "Suspended: too many requests" or "timeout". A suspended engine is skipped
	// without a network call, so an all-suspended query returns 200 + no results
	// near-instantly; without this field that is indistinguishable from an
	// honest zero-hit search.
	UnresponsiveEngines [][]string `json:"unresponsive_engines"`
}

type searchHit struct {
	Title         string `json:"title"`
	URL           string `json:"url"`
	Content       string `json:"content"`
	Engine        string `json:"engine"`
	PublishedDate string `json:"publishedDate"`
	// Engines and Positions are parallel arrays: SearXNG merges every engine's
	// ranking into one list and records, per result, which engines returned it
	// and at what rank in each engine's OWN list. Together they reconstruct
	// each engine's raw ranking from a single response — no per-engine fan-out
	// needed. Score is SearXNG's merged rank weight (see searx/results.py).
	Engines   []string `json:"engines"`
	Positions []int    `json:"positions"`
	Score     float64  `json:"score"`
}

// Search runs the query against SearXNG and returns up to opts.Limit results.
func (s *Searcher) Search(ctx context.Context, query string, opts domain.SearchOptions) (domain.SearchReport, error) {
	if strings.TrimSpace(query) == "" {
		return domain.SearchReport{}, fmt.Errorf("%w: query is empty", domain.ErrInvalidQuery)
	}

	// A caller that logs its own completion line passes the id in (see
	// observability.WithQueryID) so that line joins the audit lines.
	queryID := observability.QueryIDFrom(ctx)
	if queryID == "" {
		queryID = observability.NewQueryID()
	}
	params := url.Values{}
	scoped := siteScoped(query, opts.Site)
	params.Set("q", scoped)
	params.Set("format", "json")
	// Only when the operator actually made it into the query: an invalid Site is
	// dropped by siteScoped, and narrowing the engine pool for a search that is
	// no longer site-scoped would cost recall for nothing.
	if s.siteEngines != "" && scoped != query {
		params.Set("engines", s.siteEngines)
	}
	if opts.TimeRange != "" {
		params.Set("time_range", opts.TimeRange)
	}
	if opts.Language != "" {
		params.Set("language", opts.Language)
	}

	// Pacing is bounded by maxWait, not left to run to the caller's deadline. At
	// a quota of 14/90s a fan-out of parallel searches serializes behind one
	// slot, and an unbounded wait would let the last caller queue for minutes —
	// past the HTTP server's write timeout, which drops the connection with no
	// response body at all. Failing fast with a timeout tells the caller to back
	// off, and the limiter's outcome="canceled" series makes the pressure
	// visible. The error is classified rather than returned raw: a local pacing
	// wait must not be reported to the caller as an upstream SearXNG failure.
	if s.limiter != nil {
		waitCtx, cancel := context.WithTimeout(ctx, s.maxWait)
		release, lerr := s.limiter.Acquire(waitCtx, s.Name(), s.searchURL)
		cancel()
		if lerr != nil {
			return domain.SearchReport{}, httpx.ClassifyClientError(lerr, domain.KindUpstreamError)
		}
		defer release()
	}

	// Timed from here on purpose: the limiter above can hold a query for up to
	// maxWait, and folding that into duration_ms would report local
	// backpressure as upstream latency — the opposite of what an operator
	// comparing engine pools needs. Queue time has its own metric
	// (omnifeed_domain_limiter_wait_seconds).
	started := time.Now()
	// The admitted rate: counted here, past the limiter and before the call, so
	// it measures what the engines behind SearXNG actually saw — not what the
	// callers asked for.
	if s.metrics != nil {
		s.metrics.ObserveSearxngQuery(scoped != query)
	}
	resp, err := s.client.DoRetry(ctx, http.MethodGet, s.searchURL+"?"+params.Encode(),
		nil, nil, httpx.RetryConfig{BaseDelay: retryBaseDelay})
	if err != nil {
		return domain.SearchReport{}, httpx.ClassifyClientError(err, domain.KindUpstreamError)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return domain.SearchReport{}, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return domain.SearchReport{}, &domain.FetchError{
			Kind:       domain.KindForStatus(resp.StatusCode),
			StatusCode: resp.StatusCode,
			Err:        fmt.Errorf("searxng returned %d (is the json format enabled in settings.yml?)", resp.StatusCode),
		}
	}

	var sr searchResponse
	if err := json.Unmarshal(body, &sr); err != nil {
		return domain.SearchReport{}, fmt.Errorf("decode response: %w", err)
	}

	// Zero results with a failure report is ambiguous: SearXNG lists only the
	// engines that failed, not how many ran, so "all engines suspended" (a real
	// outage) is indistinguishable from "some engines were in cooldown and the
	// rest honestly found nothing". Engine cooldowns are near-constant with a
	// wide engine pool, so treating this as an error turns honest zero-hit
	// queries into failures (and pages). Return what we have and log the report.
	if len(sr.UnresponsiveEngines) > 0 {
		s.logger.WarnContext(ctx, "searxng returned partial results",
			"unresponsive_engines", formatUnresponsive(sr.UnresponsiveEngines),
			"results", len(sr.Results))
		s.countUnresponsive(sr.UnresponsiveEngines)
		// The line above joins every failure into one string, which reads fine
		// and cannot be aggregated. These carry engine and reason as their own
		// fields so a log store can group by them.
		s.logUnresponsive(ctx, queryID, sr.UnresponsiveEngines)
	}

	// Zero results with NO failure report is the shape a silently blocked pool
	// produces — several engines answer a block with HTTP 200 and an empty
	// result set, which SearXNG cannot tell apart from an honest zero-hit
	// query. Neither can this code, so it does not fail the search. It records
	// the two signals that let the difference be seen over time: which engines
	// are still contributing rows, and how often searches come back empty.
	rows := engineRows(sr.Results)
	s.countEngineResults(rows)
	if len(sr.Results) == 0 && len(sr.UnresponsiveEngines) == 0 {
		s.logger.WarnContext(ctx, "searxng returned no results and no failure report",
			"query", scoped, "site_scoped", scoped != query)
		if s.metrics != nil {
			s.metrics.ObserveEmptySearch(scoped != query)
		}
	}

	s.countZeroResultEngines(rows, len(sr.Results), sr.UnresponsiveEngines)

	s.observeRanks(sr.Results)
	s.logAudit(ctx, queryID, query, scoped, opts, sr, rows, time.Since(started))

	results := make([]domain.SearchResult, 0, len(sr.Results))
	for _, hit := range sr.Results {
		results = append(results, domain.SearchResult{
			Title:         hit.Title,
			URL:           hit.URL,
			Snippet:       hit.Content,
			Engine:        hit.Engine,
			PublishedDate: hit.PublishedDate,
		})
		if opts.Limit > 0 && len(results) >= opts.Limit {
			break
		}
	}
	return domain.SearchReport{
		Results:        results,
		DegradedReason: degradation(s.criticalAsked(scoped != query), rows, sr.UnresponsiveEngines),
	}, nil
}

// criticalAsked returns the critical engines this search actually asked. A
// site-scoped search with SiteEngines set runs on that list alone.
func (s *Searcher) criticalAsked(siteScoped bool) []string {
	if siteScoped {
		return s.criticalSiteEngines
	}
	return s.criticalEngines
}

// criticalAmong returns the critical engines a site-scoped search asks: those
// in siteEngines, or all of them when siteEngines is empty (the whole pool).
func criticalAmong(critical, siteEngines []string) []string {
	if len(siteEngines) == 0 {
		return critical
	}
	var asked []string
	for _, engine := range critical {
		if slices.Contains(siteEngines, engine) {
			asked = append(asked, engine)
		}
	}
	return asked
}

// siteScoped prefixes the query with a `site:` operator when the caller asked
// for one. SearXNG passes the operator through to the engines rather than
// filtering itself, so this is the same restriction a human types into Google
// or Brave. An invalid site value is dropped rather than rejected: it is a
// narrowing hint, and a failed search is worse for the caller than a wide one.
func siteScoped(query, site string) string {
	if site == "" || !domain.ValidSiteFilter(site) {
		return query
	}
	return "site:" + site + " " + query
}

// countUnresponsive increments the unresponsive-engine counter for each
// [engine, error_type] pair SearXNG reported. The engine name is a bounded set
// on a self-hosted instance (its own engine list); the error string is
// upstream-controlled free text, so it is normalized to a fixed vocabulary
// before becoming a label — a SearXNG upgrade that embeds detail in its
// messages must not mint unbounded permanent series. Malformed entries (empty
// pair or blank engine name) are skipped silently; a missing error type counts
// as "unknown" — the engine still failed.
func (s *Searcher) countUnresponsive(pairs [][]string) {
	if s.metrics == nil {
		return
	}
	for _, pair := range pairs {
		if len(pair) == 0 || pair[0] == "" {
			continue
		}
		errType := "unknown"
		if len(pair) > 1 && pair[1] != "" {
			errType = normalizeEngineError(pair[1])
		}
		s.metrics.ObserveUnresponsiveEngine(pair[0], errType)
		// Mint the engine's results series at zero. A counter that never
		// existed cannot go flat, so an engine already failing when the process
		// started would be invisible to a rate()-based alert; naming it here
		// creates the series the moment SearXNG first mentions the engine.
		s.metrics.ObserveEngineResults(pair[0], 0)
	}
}

// countEngineResults adds each engine's rows (see engineRows) to its results
// counter. rows covers the full response rather than the caller's limited
// slice — the metric answers "is this engine still returning anything", which
// a caller-side limit would distort. A row found by several engines counts for
// each of them: SearXNG names only the first in the legacy `engine` field, and
// an engine that only ever co-finds rows would otherwise look silent. Rows
// with no engine name are skipped: the label must stay bounded by the
// instance's own engine list.
func (s *Searcher) countEngineResults(rows map[string]int) {
	if s.metrics == nil {
		return
	}
	for engine, n := range rows {
		if engine == "" {
			continue
		}
		s.metrics.ObserveEngineResults(engine, n)
	}
}

// engineRows tallies how many rows each engine contributed, counting every
// engine credited for a result (SearXNG's `engines` array), not just the one in
// the legacy `engine` field. It is computed once per search and shared by the
// audit line and the zero-results counter.
func engineRows(hits []searchHit) map[string]int {
	rows := make(map[string]int, len(hits))
	for _, hit := range hits {
		for _, engine := range hitEngines(hit) {
			rows[engine]++
		}
	}
	return rows
}

// countZeroResultEngines counts, once per search, each engine that contributed
// nothing while the search as a whole returned rows — the silent-block
// signature: an engine blocked by its upstream answers HTTP 200 with an empty
// result set and no unresponsive_engines entry, so nothing else names it.
//
// Two exclusions. A search that returned nothing at all says nothing about any
// single engine (that case has its own counter, see ObserveEmptySearch). And an
// engine SearXNG reported unresponsive failed OPENLY: it is already counted as
// such, and letting cooldowns — near-constant on a wide pool — feed this counter
// would bury the silent case they exist to isolate.
//
// The pool is learned at runtime: an engine can only be counted once the
// process has seen it named in a response. An engine already blocked when the
// process started mints no series at all, the same caveat
// omnifeed_searxng_engine_results_total carries.
func (s *Searcher) countZeroResultEngines(rows map[string]int, total int, unresponsive [][]string) {
	if s.metrics == nil {
		return
	}
	for engine := range rows {
		s.seenEngines.Store(engine, struct{}{})
	}
	for _, pair := range unresponsive {
		if len(pair) > 0 && pair[0] != "" {
			s.seenEngines.Store(pair[0], struct{}{})
		}
	}
	if total == 0 {
		return
	}
	failed := make(map[string]struct{}, len(unresponsive))
	for _, pair := range unresponsive {
		if len(pair) > 0 {
			failed[pair[0]] = struct{}{}
		}
	}
	s.seenEngines.Range(func(key, _ any) bool {
		engine := key.(string)
		if _, reported := failed[engine]; !reported && rows[engine] == 0 {
			s.metrics.ObserveEngineZeroResults(engine)
		}
		return true
	})
}

// normalizeEngineError maps SearXNG's free-text unresponsive reasons onto a
// closed label vocabulary. Substring checks, most specific first: SearXNG
// composes messages like "Suspended: too many requests" or "CAPTCHA required",
// and exception class names leak through as-is.
func normalizeEngineError(msg string) string {
	m := strings.ToLower(msg)
	switch {
	case strings.Contains(m, "captcha"):
		return "captcha"
	case strings.Contains(m, "too many request"):
		return "too_many_requests"
	case strings.Contains(m, "access denied"):
		return "access_denied"
	case strings.Contains(m, "timeout"):
		return "timeout"
	case strings.Contains(m, "suspended"):
		return "suspended"
	default:
		return "error"
	}
}

// formatUnresponsive renders SearXNG's [[engine, message], …] pairs as
// "brave: Suspended: too many requests; duckduckgo: timeout". Entries are
// tolerated with a missing message (SearXNG has emitted 1-element pairs).
func formatUnresponsive(pairs [][]string) string {
	parts := make([]string, 0, len(pairs))
	for _, pair := range pairs {
		switch len(pair) {
		case 0:
			continue
		case 1:
			parts = append(parts, pair[0])
		default:
			parts = append(parts, pair[0]+": "+pair[1])
		}
	}
	return strings.Join(parts, "; ")
}

// --- audit log ---
//
// The per-search record that makes engine quality measurable. It is a data
// feed, not diagnostics, so it is gated by its own setting and emitted at INFO
// (see config.Config.SearchAudit).
//
// SHAPE: one flat line per fact, never a nested table. Log stores that flatten
// JSON — VictoriaLogs among them — turn arrays into opaque strings, so a line
// carrying `positions: [1,1,4,7]` stores the literal text "[1, 1, 4, 7]" and
// can never be grouped or averaged. One line per (engine, result) keeps every
// value in a field of its own, which is what makes `stats by (engine)` work.
// Lines are joined by query_id.

const (
	auditOff     = "off"
	auditSummary = "summary"
	auditFull    = "full"
)

// logAudit emits the search-level line, plus the per-result position table in
// "full" mode.
func (s *Searcher) logAudit(ctx context.Context, queryID, query, scoped string, opts domain.SearchOptions, sr searchResponse, rows map[string]int, took time.Duration) {
	if s.auditDisabled() {
		return
	}
	// engine_rows is rendered as "engine=n" pairs rather than a map or an
	// array, for the same flattening reason as above: it stays greppable in
	// every store, and the authoritative per-engine numbers are the
	// omnifeed_search_engine_* metrics anyway.
	s.logger.InfoContext(ctx, "search audit",
		"query_id", queryID,
		"query", query,
		"site", opts.Site,
		"time_range", opts.TimeRange,
		"site_scoped", scoped != query,
		"total", len(sr.Results),
		"limit", opts.Limit,
		"duration_ms", took.Milliseconds(),
		"engine_rows", formatRows(rows),
	)
	if s.audit != auditFull {
		return
	}
	for mergedRank, hit := range sr.Results {
		engines := hitEngines(hit)
		unique := len(engines) == 1
		for i, engine := range engines {
			// rank 0 records "this engine returned it, position unknown".
			rank := rankOf(hit, i)
			s.logger.InfoContext(ctx, "search result",
				"query_id", queryID,
				"engine", engine,
				"position", rank,
				"merged_rank", mergedRank+1,
				"score", hit.Score,
				"url", hit.URL,
				"unique", unique,
			)
		}
	}
}

// logUnresponsive emits one line per failed engine, with engine and reason as
// separate fields.
func (s *Searcher) logUnresponsive(ctx context.Context, queryID string, pairs [][]string) {
	if s.auditDisabled() {
		return
	}
	for _, pair := range pairs {
		if len(pair) == 0 || pair[0] == "" {
			continue
		}
		reason := ""
		if len(pair) > 1 {
			reason = pair[1]
		}
		s.logger.InfoContext(ctx, "search engine unresponsive",
			"query_id", queryID,
			"engine", pair[0],
			"reason", reason,
			"reason_class", normalizeEngineError(reason),
		)
	}
}

// hitEngines returns the engines that produced a result. SearXNG sends the
// `engines` array; a response carrying only the legacy `engine` field falls
// back to it, so the audit log and the metrics still credit the engine
// instead of reporting an empty pool for the same search.
func hitEngines(hit searchHit) []string {
	if len(hit.Engines) > 0 {
		return hit.Engines
	}
	if hit.Engine != "" {
		return []string{hit.Engine}
	}
	return nil
}

// rankOf returns the engine's own position for the i-th engine of a hit, or 0
// when SearXNG did not report one. Positions is parallel to Engines, but it is
// upstream data: a short or absent array must not panic.
func rankOf(hit searchHit, i int) int {
	if i < len(hit.Positions) {
		return hit.Positions[i]
	}
	return 0
}

// observeRanks feeds the two aggregate metrics. It runs whatever the audit
// setting is: these carry no query text and no URLs, so there is nothing to
// gate.
func (s *Searcher) observeRanks(hits []searchHit) {
	if s.metrics == nil {
		return
	}
	for _, hit := range hits {
		engines := hitEngines(hit)
		unique := len(engines) == 1
		for i, engine := range engines {
			if engine == "" {
				continue
			}
			// An unknown rank is passed through as 0 rather than skipped: the
			// metric drops it from the histogram but still counts a unique
			// contribution. Skipping here would lose that.
			s.metrics.ObserveEngineRank(engine, rankOf(hit, i), unique)
		}
	}
}

// auditDisabled reports whether the audit log is disabled. The empty string counts
// as off so a zero-valued Config keeps the previous behaviour.
func (s *Searcher) auditDisabled() bool {
	return s.audit == "" || s.audit == auditOff
}

// formatRows renders per-engine row counts as a stable, sorted "engine=n"
// string.
func formatRows(rows map[string]int) string {
	if len(rows) == 0 {
		return ""
	}
	names := make([]string, 0, len(rows))
	for engine := range rows {
		names = append(names, engine)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, engine := range names {
		parts = append(parts, engine+"="+strconv.Itoa(rows[engine]))
	}
	return strings.Join(parts, " ")
}

// retryBaseDelay is the first backoff before a retry; zero means the httpx default.
// A var so the tests can shorten it (see main_test.go).
var retryBaseDelay time.Duration
