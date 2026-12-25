package observability

import (
	"net/http"
	"net/http/pprof"
	"regexp"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics holds Prometheus collectors emitted by the proxy.
type Metrics struct {
	registry *prometheus.Registry

	RequestsTotal           *prometheus.CounterVec   // engine, tenant, status, reason, cache
	RequestAttempts         *prometheus.CounterVec   // upstream, attempt (first|retry)
	RequestSecs             *prometheus.HistogramVec // engine, status, reason
	UpstreamSecs            *prometheus.HistogramVec // upstream, op, status
	LimiterWaitSecs         *prometheus.HistogramVec // engine
	RatelimitErrors         *prometheus.CounterVec   // op
	RatelimitPenalties      *prometheus.CounterVec   // upstream
	RatelimitDegraded       *prometheus.GaugeVec     // scope
	ResponseChars           *prometheus.HistogramVec // engine
	EngineFallbacks         *prometheus.CounterVec   // from_engine, reason
	SearxngUnresponsive     *prometheus.CounterVec   // engine, error
	SearxngEngineHits       *prometheus.CounterVec   // engine
	SearxngEmpty            *prometheus.CounterVec   // scoped
	SearxngQueries          *prometheus.CounterVec   // scoped
	SearxngEngineZero       *prometheus.CounterVec   // engine
	RedditRounds            prometheus.Histogram
	RedditMethodCalls       *prometheus.CounterVec // method, outcome
	RedditMethodUp          *prometheus.GaugeVec   // method
	RedditMethodLastSuccess *prometheus.GaugeVec   // method
	RedditRemaining         *prometheus.GaugeVec   // method
	RedditSessionExpiry     prometheus.Gauge
	RedditInPageRequests    *prometheus.CounterVec   // kind
	SearchesTotal           *prometheus.CounterVec   // searcher, status, reason, scoped
	SearchSecs              *prometheus.HistogramVec // searcher, status
	SearchFallbacks         *prometheus.CounterVec   // from, to, trigger, reason, outcome
	SearchEnginePos         *prometheus.HistogramVec // engine
	SearchEngineUnique      *prometheus.CounterVec   // engine
	CacheRequests           *prometheus.CounterVec   // result
	CacheBytes              prometheus.Gauge
	CacheBackend            *prometheus.GaugeVec   // backend
	CacheBackendErrors      *prometheus.CounterVec // op, kind

	HTTPRequests *prometheus.CounterVec   // server, route, code
	HTTPSecs     *prometheus.HistogramVec // server, route
	HTTPInFlight *prometheus.GaugeVec     // server
	MCPToolCalls *prometheus.CounterVec   // tool, outcome, client
	MCPToolSecs  *prometheus.HistogramVec // tool, outcome
	DependencyUp *prometheus.GaugeVec     // dependency
	BuildInfo    *prometheus.GaugeVec     // version
}

// NewMetrics builds and registers all collectors.
func NewMetrics() *Metrics {
	reg := prometheus.NewRegistry()
	m := &Metrics{
		registry: reg,
		RequestsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "omnifeed_requests_total",
			Help: `Total crawl requests (fetch_url and /crawl) by engine, tenant, status, failure reason, and response-cache result: cache="hit" (served from the fetch cache, or shared with an identical in-flight fetch), "miss" (fetched upstream), "bypass" (caller passed no_cache) or "off" (the cache is disabled). Errors are never served from the cache, so they carry miss, bypass or off.`,
		}, []string{"engine", "tenant", "status", "reason", "cache"}),
		RequestAttempts: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "omnifeed_request_attempts_total",
			Help: `HTTP attempts by the retrying client, by upstream, split into the first try and retries. attempt="retry" is retry volume; it drops when a non-transient block stops being re-driven.`,
		}, []string{"upstream", "attempt"}),
		RequestSecs: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "omnifeed_request_seconds",
			Help: "Crawl latency by engine, status, and failure reason (reason=\"ok\" on success). Cache hits are NOT observed here: a hit costs microseconds and would drag every quantile toward zero; their count is omnifeed_requests_total{cache=\"hit\"}.",
			// 14 buckets → top ~409.6s: end-to-end can stack limiter wait +
			// 3 retried 90s attempts (or a 4m Reddit crawl); a 102.4s ceiling
			// would push exactly the pathological tail into +Inf.
			Buckets: prometheus.ExponentialBuckets(0.05, 2, 14),
		}, []string{"engine", "status", "reason"}),
		UpstreamSecs: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "omnifeed_upstream_seconds",
			Help:    "Upstream HTTP round-trip latency per attempt (request start until the response body is fully read, or transport error). One observation per attempt, so a 3-try DoRetry records 3.",
			Buckets: prometheus.ExponentialBuckets(0.05, 2, 12),
		}, []string{"upstream", "op", "status"}),
		LimiterWaitSecs: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "omnifeed_domain_limiter_wait_seconds",
			Help: "Time spent blocked in per-domain limiter acquisition (semaphore wait + politeness delay); ~0 when uncontended. outcome=\"canceled\" is a wait that died in the queue (caller gave up) — the worst waits, which never acquire. outcome=\"budget_exceeded\" is the fast-fail: the pacing wait was longer than the caller's remaining deadline, so the limiter refused to queue at all and the request cost ~0 seconds (reason=\"quota_exhausted\" on the request metric).",
			// 14 buckets → top ~81.9s: queued-behind-a-slow-domain waits run
			// to the caller's deadline (90s crawl timeouts), well past 20s.
			Buckets: prometheus.ExponentialBuckets(0.01, 2, 14),
		}, []string{"engine", "outcome"}),
		// The distributed limiter's backend is a single point of failure, so it
		// fails open: these two say when that happened, since no crawl ever
		// fails because of it and no `reason` label ever changes.
		RatelimitErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "omnifeed_ratelimit_backend_errors_total",
			Help: `Failed Redis operations in the distributed rate limiter, by operation: op="acquire" (the admission attempt — the limiter then paces in process), op="release" (the completion bump) or op="penalize" (an upstream Retry-After hold); the latter two cost pacing accuracy only. The Reddit method chain's shared state adds op="reddit_method_read", "reddit_method_hold" and "reddit_method_clear"; on a failure the chain keeps its holds per pod for 30s.`,
		}, []string{"op"}),
		// The upstream label, never the host: hosts are unbounded, upstreams are
		// the closed set this client already labels its attempts with.
		RatelimitPenalties: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "omnifeed_ratelimit_penalties_total",
			Help: "Upstream Retry-After headers (on 429 or 503) fed back into the limiters as a hold on that host, by upstream. Rising means an upstream is telling omnifeed to slow down — the signal that precedes a CAPTCHA or a block.",
		}, []string{"upstream"}),
		RatelimitDegraded: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "omnifeed_ratelimit_degraded",
			Help: "1 while pacing is degraded to per-pod limits because the Redis backend is unreachable, 0 while it is shared, by limiter scope. Scope reddit_methods is the Reddit method chain's shared holds. Always 0 when distributed rate limiting is off (OMNIFEED_REDIS_URL unset).",
		}, []string{"scope"}),
		ResponseChars: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "omnifeed_response_chars",
			Help:    "Extracted content length in characters on successful crawls, pre-truncation (the engine's output, not what a transport delivered after max_chars) — comparable across transports, the quality guard for scrape-option changes.",
			Buckets: prometheus.ExponentialBuckets(100, 4, 10),
		}, []string{"engine"}),
		EngineFallbacks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "omnifeed_engine_fallbacks_total",
			Help: "Re-crawls via the generic fallback engine after a dedicated engine failed, by failing engine and classified failure reason.",
		}, []string{"from_engine", "reason"}),
		SearxngUnresponsive: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "omnifeed_searxng_unresponsive_engines_total",
			Help: "SearXNG engines reported unresponsive per search (the unresponsive_engines field), by engine and error type.",
		}, []string{"engine", "error"}),
		SearxngEngineHits: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "omnifeed_searxng_engine_results_total",
			Help: "Result rows returned per SearXNG engine; a row several engines found counts for each of them. The silent-block detector: an engine blocked by its upstream keeps answering HTTP 200 with an empty result set and no unresponsive_engines entry, so it goes flat here while the rest of the pool keeps moving. Alert on the divergence, not on the absolute rate. Series start at 0 at startup for the OMNIFEED_SEARXNG_SITE_ENGINES engines and, once SearXNG's /config answers, for every engine it has enabled, so increase() counts a pod's first results. CAVEAT: an engine neither of those names gets a series only once a response names it (a returned row, or an unresponsive_engines entry); if /config never answered, an engine ALREADY blocked silently when the process started mints no series at all. Pair the rule with absent_over_time() over the engines you expect in the pool.",
		}, []string{"engine"}),
		SearxngEmpty: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "omnifeed_searxng_empty_searches_total",
			Help: "Searches that returned zero results AND no unresponsive_engines report. SearXNG cannot distinguish these from an honest zero-hit query, so a rising rate — especially with scoped=\"true\" — is the signature of engines that block silently.",
		}, []string{"scoped"}),
		// The ADMITTED query rate: one increment per query actually sent to
		// SearXNG. omnifeed_search_requests_total counts what CALLERS asked
		// for, which diverges from this the moment pacing refuses anything —
		// and the difference was only reconstructable from the audit log.
		SearxngQueries: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "omnifeed_searxng_queries_total",
			Help: "Queries actually sent to SearXNG (past the limiter, before the HTTP call), by whether a `site:` filter was applied. The admitted rate — compare with omnifeed_search_requests_total to see what pacing refused, and with the engines' own quotas to see how close the pool is to its limits.",
		}, []string{"scoped"}),
		// The per-search complement of SearxngEngineHits: that counter goes flat
		// for a silently blocked engine, which is only visible against the rest
		// of the pool; this one names the engine directly, once per search it
		// sat out while the pool answered.
		SearxngEngineZero: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "omnifeed_searxng_engine_zero_results_total",
			Help: "Searches in which one engine contributed no rows while the search as a whole did return results, by engine — the silent-block signature (an engine blocked by its upstream answers HTTP 200 with an empty result set and no unresponsive_engines entry). Engines SearXNG reported unresponsive for that search are excluded: those failed openly and are counted by omnifeed_searxng_unresponsive_engines_total. Only engines the process has already seen answer can be counted, so pair with absent_over_time() for an engine blocked since startup.",
		}, []string{"engine"}),
		RedditRounds: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "omnifeed_reddit_expansion_rounds",
			Help:    "Number of /api/morechildren rounds per Reddit crawl.",
			Buckets: prometheus.LinearBuckets(0, 5, 9),
		}),
		RedditMethodCalls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "omnifeed_reddit_method_calls_total",
			Help: "Reddit calls per chain method (client_id, session, browser) and outcome: ok, error (no failover), or the failure kind that moved the call to the next method.",
		}, []string{"method", "outcome"}),
		RedditMethodUp: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "omnifeed_reddit_method_up",
			Help: "1 when a configured Reddit method is in use, 0 while it is skipped after a failure. Only configured methods appear.",
		}, []string{"method"}),
		RedditMethodLastSuccess: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "omnifeed_reddit_method_last_success_timestamp_seconds",
			Help: "Unix time of the last call a Reddit method answered (outcome ok or incomplete); 0 until it has. Only configured methods appear.",
		}, []string{"method"}),
		RedditRemaining: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "omnifeed_reddit_ratelimit_remaining",
			Help: "X-Ratelimit-Remaining of the last answer Reddit sent to a direct method (client_id, session): requests left in the current window.",
		}, []string{"method"}),
		RedditInPageRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "omnifeed_reddit_inpage_requests_total",
			Help: `Requests a browser page sent to Reddit itself, on top of its page load, by kind: kind="listing" (scroll batches), kind="thread" ("more replies"). Charged to OMNIFEED_REDDIT_QUOTA once the page answers. Page loads plus these are what Reddit counts against the IP.`,
		}, []string{"kind"}),
		RedditSessionExpiry: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "omnifeed_reddit_session_expiry_timestamp_seconds",
			Help: "Unix time the configured reddit_session cookie expires; a human must log in again before it. 0 when no cookie is set or its expiry is unreadable.",
		}),
		SearchesTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "omnifeed_search_requests_total",
			Help: "Total search queries by searcher, status, failure reason, and whether a `site:` filter was applied.",
		}, []string{"searcher", "status", "reason", "scoped"}),
		SearchFallbacks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "omnifeed_search_fallbacks_total",
			Help: "Searches handed to a backup searcher, by primary (from), backup (to), why (trigger: error, empty, thin, degraded), the primary's classified failure (reason: ok unless trigger=error, e.g. quota_exhausted or timeout) and how the backup did (outcome: served, empty, failed, canceled).",
		}, []string{"from", "to", "trigger", "reason", "outcome"}),
		SearchSecs: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "omnifeed_search_request_seconds",
			Help:    "Search latency by searcher and status.",
			Buckets: prometheus.ExponentialBuckets(0.05, 2, 10),
		}, []string{"searcher", "status"}),
		// Where in its own ranking an engine placed the rows it contributed.
		// Buckets are ranks, not seconds: 1-3 is a result a caller actually
		// reads, 20+ is filler. An engine whose distribution sits deep is
		// contributing volume, not answers.
		SearchEnginePos: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "omnifeed_search_engine_position_rank",
			Help:    "Per-engine rank of each result an engine returned.",
			Buckets: []float64{1, 2, 3, 5, 10, 20, 50},
		}, []string{"engine"}),
		// Results NO other engine in the pool returned. This is the metric that
		// decides whether an engine earns its slot: an engine with high volume
		// and near-zero unique contribution is duplicating the pool and can be
		// dropped without losing anything.
		SearchEngineUnique: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "omnifeed_search_engine_unique_results_total",
			Help: "Results contributed by exactly one engine, by that engine.",
		}, []string{"engine"}),
		CacheRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "omnifeed_cache_requests_total",
			Help: `fetch_url response-cache lookups by result: hit (served from cache or shared with an identical in-flight fetch), miss (fetched upstream), bypass (caller passed no_cache), error (cache backend failed; served as a miss).`,
		}, []string{"result"}),
		CacheBytes: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "omnifeed_cache_bytes",
			Help: "Approximate bytes held by the in-process fetch_url response cache (LRU backend only; the Redis backend is shared and not measured per pod).",
		}),
		CacheBackend: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "omnifeed_cache_backend",
			Help: `The fetch_url response cache's active backend: 1 on "redis" or "memory", 0 on the other. memory with OMNIFEED_REDIS_URL set means Redis refused the cache (see omnifeed_cache_backend_errors_total{kind="noperm"}).`,
		}, []string{"backend"}),
		CacheBackendErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "omnifeed_cache_backend_errors_total",
			Help: `Redis errors in the fetch_url response cache by op (get|set|probe) and kind: noperm (ACL/auth refusal; the cache switches to the in-process backend), transient (timeout, refused connection…; cooldown and retry), other (startup probe: an answer the cache cannot use).`,
		}, []string{"op", "kind"}),
	}
	m.HTTPRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "omnifeed_http_requests_total",
		Help: `HTTP requests served, by server (loader|mcp|obs), route (/crawl, /search, /mcp, /mcp/sse, /livez, /readyz, /metrics, other) and status code.`,
	}, []string{"server", "route", "code"})
	m.HTTPSecs = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "omnifeed_http_request_seconds",
		Help: "HTTP request latency by server and route, until the handler returns. The SSE streams (GET /mcp, /mcp/sse) are counted in omnifeed_http_requests_total but not observed here: their duration is the connection's lifetime.",
		// 14 buckets, 5ms → ~745s: a /crawl
		// batch can run to the 300s write timeout.
		Buckets: prometheus.ExponentialBuckets(0.005, 2.5, 14),
	}, []string{"server", "route"})
	m.HTTPInFlight = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "omnifeed_http_in_flight",
		Help: "HTTP requests currently being served, by server (open SSE streams included).",
	}, []string{"server"})
	m.MCPToolCalls = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "omnifeed_mcp_tool_calls_total",
		Help: `MCP tools/call requests by tool, outcome (ok|error|invalid_params) and client (claude-code|opencode|openwebui|thedigestif|cursor|other — from the MCP clientInfo when the client sent one, else the User-Agent).`,
	}, []string{"tool", "outcome", "client"})
	m.MCPToolSecs = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "omnifeed_mcp_tool_seconds",
		Help:    "MCP tools/call handler latency by tool and outcome, cache hits included (the per-engine crawl latency without them is omnifeed_request_seconds).",
		Buckets: prometheus.ExponentialBuckets(0.005, 2.5, 14),
	}, []string{"tool", "outcome"})
	m.DependencyUp = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "omnifeed_dependency_up",
		Help: "1 when the last periodic check of a dependency (crawl4ai, searxng, redis) succeeded, 0 when it failed. Only configured dependencies have a series. Readiness does not depend on these: omnifeed keeps serving what it can.",
	}, []string{"dependency"})
	m.BuildInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "omnifeed_build_info",
		Help: "Always 1; the version label is the running build.",
	}, []string{"version"})
	reg.MustRegister(m.HTTPRequests, m.HTTPSecs, m.HTTPInFlight, m.MCPToolCalls, m.MCPToolSecs,
		m.DependencyUp, m.BuildInfo, panicsTotal)
	reg.MustRegister(m.RequestsTotal, m.RequestAttempts, m.RequestSecs, m.UpstreamSecs,
		m.LimiterWaitSecs, m.RatelimitErrors, m.RatelimitPenalties, m.RatelimitDegraded,
		m.ResponseChars, m.EngineFallbacks, m.SearxngUnresponsive,
		m.SearxngEngineHits, m.SearxngEmpty, m.SearxngQueries, m.SearxngEngineZero,
		m.RedditRounds, m.RedditMethodCalls, m.RedditMethodUp, m.RedditMethodLastSuccess, m.RedditRemaining, m.RedditSessionExpiry, m.RedditInPageRequests, m.SearchesTotal, m.SearchSecs, m.SearchFallbacks,
		m.SearchEnginePos, m.SearchEngineUnique, m.CacheRequests, m.CacheBytes,
		m.CacheBackend, m.CacheBackendErrors)
	reg.MustRegister(
		// The default go_* set plus the runtime/metrics GC, scheduler and GC-CPU
		// subset (go_gc_*, go_sched_*, go_cpu_classes_gc_*) — not MetricsAll,
		// which adds ~100 series nobody reads. go_sched_latencies_seconds is
		// exported for dashboards only: Go 1.26+ misreports it (golang/go#79391),
		// so nothing should alert on it.
		collectors.NewGoCollector(collectors.WithGoCollectorRuntimeMetrics(
			collectors.GoRuntimeMetricsRule{Matcher: goRuntimeMetrics},
		)),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	return m
}

// goRuntimeMetrics selects the runtime/metrics names exported beyond the
// default Go collector set: GC, scheduler, and the GC share of CPU.
var goRuntimeMetrics = regexp.MustCompile(`^/(gc|sched|cpu/classes/gc)/`)

// Cache results as the omnifeed_requests_total `cache` label. CacheOff means
// the response cache is disabled for this deployment.
const (
	CacheHit    = "hit"
	CacheMiss   = "miss"
	CacheBypass = "bypass"
	CacheOff    = "off"
)

// Observe records a single crawl result. reason is a bounded classification of
// WHY a request failed (see Reason); it is "ok" on success. cache is the
// response-cache result (CacheHit, CacheMiss, CacheBypass, CacheOff). A hit is
// counted but not timed: it never reached an engine, and its microseconds
// would make the latency histogram claim the engines got faster as the hit
// ratio rose.
func (m *Metrics) Observe(engine, tenant, status, reason, cache string, duration time.Duration) {
	m.RequestsTotal.WithLabelValues(engine, tenant, status, reason, cache).Inc()
	if cache != CacheHit {
		m.RequestSecs.WithLabelValues(engine, status, reason).Observe(duration.Seconds())
	}
}

// SetBuildInfo publishes omnifeed_build_info{version} = 1.
func (m *Metrics) SetBuildInfo(version string) {
	m.BuildInfo.WithLabelValues(version).Set(1)
}

// ObserveMCPToolCall records one MCP tools/call: tool and client must already
// be bounded (known tool names; ClientLabel output).
func (m *Metrics) ObserveMCPToolCall(tool, outcome, client string, duration time.Duration) {
	m.MCPToolCalls.WithLabelValues(tool, outcome, client).Inc()
	m.MCPToolSecs.WithLabelValues(tool, outcome).Observe(duration.Seconds())
}

// SetDependencyUp records the result of one periodic dependency check.
func (m *Metrics) SetDependencyUp(dependency string, up bool) {
	v := 0.0
	if up {
		v = 1
	}
	m.DependencyUp.WithLabelValues(dependency).Set(v)
}

// ObserveAttempt records one HTTP attempt from the retrying client against the
// named upstream. retry is false for the first try and true for each retry, so
// attempt="retry" counts the re-drives that #2's RetryableStatus veto removes
// for non-transient blocks.
func (m *Metrics) ObserveAttempt(upstream string, retry bool) {
	attempt := "first"
	if retry {
		attempt = "retry"
	}
	m.RequestAttempts.WithLabelValues(upstream, attempt).Inc()
}

// ObserveUpstream records one upstream HTTP round-trip attempt (request start
// until the response body is fully read, or transport error). status is "ok"
// for 2xx and "error" otherwise. Wired as the httpx client's OnUpstream hook.
func (m *Metrics) ObserveUpstream(upstream, op, status string, duration time.Duration) {
	m.UpstreamSecs.WithLabelValues(upstream, op, status).Observe(duration.Seconds())
}

// ObserveLimiterWait records the time an engine spent blocked acquiring the
// per-domain limiter. Wired as the DomainLimiter's OnWait hook. outcome is
// "acquired", "canceled" (the wait died in the queue) or "budget_exceeded" (the
// wait was longer than the caller's budget, so the limiter refused to queue).
func (m *Metrics) ObserveLimiterWait(engine, outcome string, duration time.Duration) {
	m.LimiterWaitSecs.WithLabelValues(engine, outcome).Observe(duration.Seconds())
}

// ObserveRatelimitBackendError counts one failed Redis operation in the
// distributed limiter. op is "acquire" or "release". Wired as the redis
// limiter's OnError hook.
func (m *Metrics) ObserveRatelimitBackendError(op string) {
	m.RatelimitErrors.WithLabelValues(op).Inc()
}

// ObserveRatelimitPenalty counts one upstream Retry-After fed back into the
// limiters as a hold on that host. upstream is the client's own upstream label,
// never the host — hosts are unbounded.
func (m *Metrics) ObserveRatelimitPenalty(upstream string) {
	m.RatelimitPenalties.WithLabelValues(upstream).Inc()
}

// SetRatelimitDegraded records whether pacing is currently degraded to per-pod
// limits because the Redis backend is unreachable. Wired as the
// FallbackLimiter's OnDegraded hook, which fires on transitions only.
//
// Keyed by scope ("domain" or "searxng"): each scope has its own
// FallbackLimiter and degrades on its own, so one recovering must not zero the
// other's signal.
func (m *Metrics) SetRatelimitDegraded(scope string, down bool) {
	v := 0.0
	if down {
		v = 1
	}
	m.RatelimitDegraded.WithLabelValues(scope).Set(v)
}

// ObserveResponseChars records the character count of a successful crawl's
// extracted content, PRE-truncation (the engine's output, before any transport
// max_chars clipping) — the quality guard for scrape-option changes. Recorded
// at the registry choke point so the label names the engine that actually
// produced the document, fallbacks included.
func (m *Metrics) ObserveResponseChars(engine string, chars int) {
	m.ResponseChars.WithLabelValues(engine).Observe(float64(chars))
}

// ObserveCache counts one fetch_url response-cache lookup by result
// (hit|miss|bypass|error).
func (m *Metrics) ObserveCache(result string) {
	m.CacheRequests.WithLabelValues(result).Inc()
}

// SetCacheBytes publishes the in-process response cache's approximate size.
func (m *Metrics) SetCacheBytes(n int) {
	m.CacheBytes.Set(float64(n))
}

// SetCacheBackend marks name (redis|memory) as the response cache's active
// backend.
func (m *Metrics) SetCacheBackend(name string) {
	for _, b := range []string{"redis", "memory"} {
		v := 0.0
		if b == name {
			v = 1
		}
		m.CacheBackend.WithLabelValues(b).Set(v)
	}
}

// ObserveCacheBackendError counts one response-cache Redis error by op
// (get|set|probe) and kind (noperm|transient|other).
func (m *Metrics) ObserveCacheBackendError(op, kind string) {
	m.CacheBackendErrors.WithLabelValues(op, kind).Inc()
}

// ObserveFallback counts one engine→generic-fallback handoff: fromEngine is the
// dedicated engine that failed, reason its classified failure (see Reason).
func (m *Metrics) ObserveFallback(fromEngine, reason string) {
	m.EngineFallbacks.WithLabelValues(fromEngine, reason).Inc()
}

// ObserveUnresponsiveEngine counts one engine SearXNG reported unresponsive on
// a search response, by engine name and error type.
func (m *Metrics) ObserveUnresponsiveEngine(engine, errType string) {
	m.SearxngUnresponsive.WithLabelValues(engine, errType).Inc()
}

// InitSearxngEngine creates every per-engine search series for engine at zero:
// results, zero-result searches, unique results, the rank histogram, and the
// unresponsive counter for each of errorTypes. increase() and rate() cannot
// count a counter's first sample, so a series born at its first value hides
// that value — after each restart, a pod's first results per engine. Minted at
// startup, the series already sits at 0 when the first search lands. Idempotent.
func (m *Metrics) InitSearxngEngine(engine string, errorTypes []string) {
	m.SearxngEngineHits.WithLabelValues(engine)
	m.SearxngEngineZero.WithLabelValues(engine)
	m.SearchEngineUnique.WithLabelValues(engine)
	m.SearchEnginePos.WithLabelValues(engine)
	for _, errType := range errorTypes {
		m.SearxngUnresponsive.WithLabelValues(engine, errType)
	}
}

// ObserveEngineResults counts the rows one SearXNG engine contributed to a
// search response. Engines that block silently — HTTP 200, no error, empty
// results — are invisible in every other metric, and this is what makes them
// visible: their series stops advancing while the rest of the pool continues.
func (m *Metrics) ObserveEngineResults(engine string, rows int) {
	m.SearxngEngineHits.WithLabelValues(engine).Add(float64(rows))
}

// ObserveEmptySearch counts a search that came back with no results and no
// failure report — the shape a silently blocked pool produces, and the shape an
// honest zero-hit query produces. scoped says whether a `site:` filter was
// applied, because the site-scoped path is where silent blocks concentrate.
func (m *Metrics) ObserveEmptySearch(scoped bool) {
	m.SearxngEmpty.WithLabelValues(strconv.FormatBool(scoped)).Inc()
}

// ObserveSearch records a single search query result. reason classifies WHY a
// search failed (see Reason); it is "ok" on success. scoped says whether the
// caller asked for a `site:` filter — site-scoped search runs on a different
// engine pool and fails for different reasons, and every existing sum() over
// this counter collapses the label anyway. SearchSecs stays keyed on
// searcher+status only — adding reason or scoped would just inflate histogram
// cardinality.
func (m *Metrics) ObserveSearch(searcher, status, reason string, scoped bool, duration time.Duration) {
	m.SearchesTotal.WithLabelValues(searcher, status, reason, strconv.FormatBool(scoped)).Inc()
	m.SearchSecs.WithLabelValues(searcher, status).Observe(duration.Seconds())
}

// ObserveSearchFallback counts one search a primary searcher handed to its
// backup: trigger says why (see failover.Trigger), reason the primary's
// classified failure ("ok" unless trigger is error — quota_exhausted there is
// omnifeed's own pacing, not an upstream fault), outcome how the backup did
// ("served", "empty" when it found nothing, "failed", "canceled" when the
// caller hung up while the backup ran).
func (m *Metrics) ObserveSearchFallback(from, to, trigger, reason, outcome string) {
	m.SearchFallbacks.WithLabelValues(from, to, trigger, reason, outcome).Inc()
}

// ObserveSearxngQuery counts one query actually sent to SearXNG — past the
// limiter, before the HTTP call. This is the rate the engines behind SearXNG
// see, which is what their own quotas are measured against; the caller-side
// counter (ObserveSearch) includes queries pacing refused.
func (m *Metrics) ObserveSearxngQuery(scoped bool) {
	m.SearxngQueries.WithLabelValues(strconv.FormatBool(scoped)).Inc()
}

// ObserveEngineZeroResults counts one search an engine contributed nothing to
// while the search itself returned rows. One increment per search per engine,
// never per row: it measures how OFTEN an engine sits out, not how much it
// missed.
func (m *Metrics) ObserveEngineZeroResults(engine string) {
	m.SearxngEngineZero.WithLabelValues(engine).Inc()
}

// ObserveEngineRank records the rank an engine gave one of its own results,
// and whether that result was unique to it. Both are aggregates only — the URL
// and the query stay in the audit log, never in a label.
func (m *Metrics) ObserveEngineRank(engine string, rank int, unique bool) {
	// rank <= 0 means SearXNG did not report this engine's own position. The
	// histogram must not see it (a zero drags every quantile down), but the
	// unique counter still must fire: whether an engine was the SOLE source of
	// a result does not depend on knowing where it ranked. Gating both on the
	// rank under-counts precisely the engines whose positions SearXNG omits —
	// and the unique counter is the number that decides whether an engine earns
	// its slot.
	if rank > 0 {
		m.SearchEnginePos.WithLabelValues(engine).Observe(float64(rank))
	}
	if unique {
		m.SearchEngineUnique.WithLabelValues(engine).Inc()
	}
}

// RegisterMetrics attaches /metrics to mux.
func (m *Metrics) RegisterMetrics(mux *http.ServeMux) {
	mux.Handle("/metrics", promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{}))
}

// RegisterPprof attaches /debug/pprof/* to mux. Opt-in via OMNIFEED_ENABLE_PPROF.
func RegisterPprof(mux *http.ServeMux) {
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
}
