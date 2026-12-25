// Package searchapi exposes the web-search use case over plain HTTP/JSON, so
// non-MCP clients (scripts, RAG pipelines, n8n, ...) can run the same
// query → result-URLs search the `web_search` MCP tool provides — no MCP client
// required. It is mounted only when a Searcher is configured.
//
//	POST /search
//	Headers: Authorization: Bearer <api_key>
//	Body:    {"query": "...", "limit": 10, "time_range": "week", "language": "en", "site": "reddit.com"}
//	Resp:    [{"title","url","snippet","engine","published_date"}, ...]
package searchapi

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/kinorai/omnifeed/internal/auth"
	"github.com/kinorai/omnifeed/internal/domain"
	"github.com/kinorai/omnifeed/internal/observability"
)

const (
	maxBodySize        = 1 << 16 // 64KB — search requests are tiny
	defaultSearchLimit = 10
)

// Server is the REST search endpoint.
type Server struct {
	searcher   domain.Searcher
	auth       auth.Authenticator
	logger     *slog.Logger
	metrics    *observability.Metrics
	maxResults int
}

// Config configures the Server.
type Config struct {
	Searcher      domain.Searcher
	Authenticator auth.Authenticator
	Logger        *slog.Logger
	Metrics       *observability.Metrics
	MaxResults    int
}

// New constructs the server.
func New(cfg Config) *Server {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.MaxResults <= 0 {
		cfg.MaxResults = 25
	}
	return &Server{
		searcher:   cfg.Searcher,
		auth:       cfg.Authenticator,
		logger:     cfg.Logger,
		metrics:    cfg.Metrics,
		maxResults: cfg.MaxResults,
	}
}

// Register attaches /search to mux.
func (s *Server) Register(mux *http.ServeMux) {
	mux.HandleFunc("/search", s.search)
}

type searchRequest struct {
	Query     string `json:"query"`
	Limit     int    `json:"limit"`
	TimeRange string `json:"time_range"`
	Language  string `json:"language"`
	// Site restricts results to one hostname (bare host, e.g. "reddit.com").
	Site string `json:"site"`
}

func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	if _, err := s.auth.Authenticate(r); err != nil {
		writeError(w, http.StatusUnauthorized, "invalid or missing API key")
		return
	}

	body := http.MaxBytesReader(w, r.Body, maxBodySize)
	defer func() { _ = body.Close() }()

	var req searchRequest
	if err := json.NewDecoder(body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	// A blank query is the caller's mistake: sent on, it fails upstream and
	// counts as a search failure.
	req.Query = strings.TrimSpace(req.Query)
	if req.Query == "" {
		writeError(w, http.StatusBadRequest, "query is required")
		return
	}

	opts := domain.SearchOptions{Limit: defaultSearchLimit}
	if req.Limit >= 1 {
		opts.Limit = req.Limit
	}
	if opts.Limit > s.maxResults {
		opts.Limit = s.maxResults
	}
	if req.TimeRange != "" && !domain.ValidTimeRange(req.TimeRange) {
		writeError(w, http.StatusBadRequest, "time_range must be one of: day, week, month, year")
		return
	}
	if req.Site != "" && !domain.ValidSiteFilter(req.Site) {
		writeError(w, http.StatusBadRequest, "site must be a bare hostname, e.g. reddit.com")
		return
	}
	opts.TimeRange = req.TimeRange
	opts.Language = req.Language
	opts.Site = req.Site

	start := time.Now()
	report, err := s.searcher.Search(r.Context(), req.Query, opts)
	if s.metrics != nil {
		s.metrics.ObserveSearch(s.searcher.Name(), observability.StatusOf(err), observability.Reason(err),
			opts.Site != "", time.Since(start))
	}
	if err != nil {
		s.logger.WarnContext(r.Context(), "search failed", "query", req.Query, "reason", observability.Reason(err), "err", err)
		// code/retryable mirror the MCP structuredContent verdict (docs/errors.md).
		f := observability.Classify(err)
		body := f.Fields()
		body["error"] = "search upstream failed: " + observability.Explain(err)
		writeJSON(w, http.StatusBadGateway, body)
		return
	}
	// Success exemplar (query-level) for latency triage — see the matching
	// "crawl completed" / "mcp tool call completed" lines.
	s.logger.InfoContext(r.Context(), "search completed", "query", req.Query,
		"results", len(report.Results), "duration_ms", time.Since(start).Milliseconds())

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(report.Results)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"error": msg})
}

func writeJSON(w http.ResponseWriter, code int, body map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}
