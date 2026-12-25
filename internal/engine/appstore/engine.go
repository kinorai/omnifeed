// Package appstore implements the App Store engine. It renders an
// apps.apple.com app page from Apple's public catalog API (the listing) and the
// app's customer-reviews feed (the latest written reviews), both keyless JSON.
//
// The browser path renders the same page as a store front with no reviews, and
// Apple answers it with HTTP 429 under light load (once in two benchmark reads on
// 2026-11-28); the two JSON endpoints answered every read in under 0.2 s.
package appstore

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kinorai/omnifeed/internal/domain"
	"github.com/kinorai/omnifeed/internal/httpx"
	"github.com/kinorai/omnifeed/internal/observability"
)

const (
	defaultAPIBase = "https://itunes.apple.com"
	defaultTimeout = 20 * time.Second // wall-clock budget per crawl
	defaultCountry = "us"
)

// hostMatcher matches apps.apple.com and the legacy itunes.apple.com app links.
var hostMatcher = regexp.MustCompile(`(?i)^(?:apps|itunes)\.apple\.com$`)

// appPath matches /{country}/app/{slug}/id{N}, with the country and the slug
// both optional, as Apple's own links write them.
var appPath = regexp.MustCompile(`^/(?:([a-z]{2})/)?app/(?:[^/]+/)?id([0-9]+)/?$`)

// Engine implements domain.Engine for App Store app pages.
type Engine struct {
	client  *httpx.Client
	limiter httpx.Limiter
	apiBase string
	timeout time.Duration
	logger  *slog.Logger
}

// Config configures an App Store Engine.
type Config struct {
	Client  *httpx.Client
	Limiter httpx.Limiter
	APIBase string        // defaults to the public catalog API; overridden in tests
	Timeout time.Duration // wall-clock budget per crawl; defaults to defaultTimeout
	Logger  *slog.Logger
}

// New returns an App Store Engine configured per cfg.
func New(cfg Config) *Engine {
	if cfg.APIBase == "" {
		cfg.APIBase = defaultAPIBase
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = defaultTimeout
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &Engine{
		client:  cfg.Client.WithUpstream("appstore", "api"),
		limiter: cfg.Limiter,
		apiBase: strings.TrimRight(cfg.APIBase, "/"),
		timeout: cfg.Timeout,
		logger:  cfg.Logger,
	}
}

// Name returns the engine identifier ("appstore").
func (*Engine) Name() string { return "appstore" }

// Matches claims app pages only. Charts, developer pages, stories and search
// fall through to the generic fallback.
func (*Engine) Matches(rawURL string) bool {
	_, ok := parseTarget(rawURL)
	return ok
}

// target is the resolved fetch plan for an app page. explicit is false when
// the URL named no store and the country is the default.
type target struct {
	country  string
	id       string
	explicit bool
}

func parseTarget(rawURL string) (target, bool) {
	u, err := url.Parse(rawURL)
	if err != nil || !hostMatcher.MatchString(u.Hostname()) {
		return target{}, false
	}
	m := appPath.FindStringSubmatch(strings.ToLower(u.Path))
	if m == nil {
		return target{}, false
	}
	if m[1] == "" {
		return target{country: defaultCountry, id: m[2]}, true
	}
	return target{country: m[1], id: m[2], explicit: true}, true
}

// Crawl renders the app behind rawURL: the listing, then its latest reviews. A
// reviews failure keeps the listing and says so; an unknown app is final.
func (e *Engine) Crawl(ctx context.Context, rawURL string, _ domain.EngineOptions) (domain.Document, error) {
	t, ok := parseTarget(rawURL)
	if !ok {
		return domain.Document{}, fmt.Errorf("unsupported app store url: %s", rawURL)
	}
	ctx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	if e.limiter != nil {
		release, lerr := e.limiter.Acquire(ctx, e.Name(), e.apiBase)
		if lerr != nil {
			return domain.Document{}, httpx.ClassifyClientError(lerr, domain.KindError)
		}
		defer release()
	}

	q := url.Values{"id": {t.id}, "country": {t.country}}
	raw, err := e.get(ctx, e.apiBase+"/lookup?"+q.Encode())
	if err != nil {
		return domain.Document{}, fmt.Errorf("fetch app: %w", err)
	}
	var lookup lookupResponse
	if err := json.Unmarshal(raw, &lookup); err != nil {
		return domain.Document{}, &domain.FetchError{Kind: domain.KindBadResponse, Err: fmt.Errorf("parse app: %w", err)}
	}
	if len(lookup.Results) == 0 {
		missing := &domain.FetchError{Kind: domain.KindNotFound,
			Err: fmt.Errorf("no app %s in the %s store", t.id, strings.ToUpper(t.country))}
		if !t.explicit {
			// A link with no store was looked up in the default one; the app may
			// still exist elsewhere, so the page itself gets its chance.
			return domain.Document{}, missing
		}
		// Apple's page for an id missing from the named store is a store front,
		// not the app: rendering it would read as a success.
		return domain.Document{}, domain.NoFallback(missing)
	}
	app := lookup.Results[0]

	meta := map[string]string{"app_id": t.id, "country": t.country}
	reviews, rerr := e.reviews(ctx, t)
	if rerr != nil {
		e.logger.WarnContext(ctx, "appstore reviews failed, listing served without them", "id", t.id, "err", rerr)
		meta["reviews_error"] = rerr.Error()
		// The listing is served, but the next call should get a chance at
		// the reviews: partial keeps it out of the response cache.
		meta[domain.PartialKey] = "true"
		meta[domain.PartialReasonKey] = observability.Reason(rerr)
	}
	meta["reviews"] = strconv.Itoa(len(reviews))
	return e.document(render(app, reviews, t.country, rerr != nil), rawURL, meta), nil
}

// reviews reads the first page of the app's most recent written reviews (up to
// 50, the feed's page size).
func (e *Engine) reviews(ctx context.Context, t target) ([]review, error) {
	raw, err := e.get(ctx, fmt.Sprintf("%s/%s/rss/customerreviews/page=1/id=%s/sortby=mostrecent/json",
		e.apiBase, url.PathEscape(t.country), url.PathEscape(t.id)))
	if err != nil {
		return nil, err
	}
	var feed reviewFeed
	if err := json.Unmarshal(raw, &feed); err != nil {
		return nil, fmt.Errorf("parse reviews: %w", err)
	}
	ens, err := feed.entries()
	if err != nil {
		return nil, fmt.Errorf("parse reviews: %w", err)
	}
	out := make([]review, 0, len(ens))
	for _, en := range ens {
		if en.Rating.Label == "" {
			continue // older feeds lead with an entry describing the app itself
		}
		out = append(out, review{
			Title:   en.Title.Label,
			Author:  en.Author.Name.Label,
			Stars:   en.Rating.Label,
			Version: en.Version.Label,
			Date:    en.Updated.Label,
			Votes:   en.VoteSum.Label,
			Body:    en.Content.Label,
		})
	}
	return out, nil
}

// get fetches an API URL and returns the raw JSON body.
func (e *Engine) get(ctx context.Context, apiURL string) ([]byte, error) {
	resp, err := e.client.DoRetry(ctx, http.MethodGet, apiURL, nil,
		map[string]string{"Accept": "application/json"}, httpx.RetryConfig{BaseDelay: retryBaseDelay})
	if err != nil {
		return nil, httpx.ClassifyClientError(err, domain.KindUpstreamError)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20)) // 10MB cap
	if err != nil {
		return nil, httpx.ClassifyClientError(err, domain.KindUpstreamError)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &domain.FetchError{
			Kind:       domain.KindForStatus(resp.StatusCode),
			StatusCode: resp.StatusCode,
			Err:        fmt.Errorf("app store api returned %d", resp.StatusCode),
		}
	}
	return body, nil
}

func (e *Engine) document(content, source string, extra map[string]string) domain.Document {
	meta := map[string]string{
		"source":              source,
		"status_code":         "200",
		domain.ContentTypeKey: domain.ContentTypeMarkdown,
	}
	maps.Copy(meta, extra)
	e.logger.Info("appstore crawl complete", "source", source, "bytes", len(content))
	return domain.Document{PageContent: content, Metadata: meta}
}

// render writes the app as markdown: the listing, what's new, the description,
// then the reviews.
func render(a app, reviews []review, country string, reviewsFailed bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", a.TrackName)
	line := func(label, v string) {
		if v != "" {
			fmt.Fprintf(&b, "- %s: %s\n", label, v)
		}
	}
	line("Developer", a.ArtistName)
	line("Price", a.FormattedPrice)
	if a.UserRatingCount > 0 {
		line("Rating", fmt.Sprintf("%.2f out of 5 from %s ratings (%s store)",
			a.AverageUserRating, groupThousands(a.UserRatingCount), strings.ToUpper(country)))
	}
	if a.Version != "" {
		line("Version", strings.TrimSpace(a.Version+" "+dateOnly(a.CurrentVersionReleaseDate, "(", ")")))
	}
	line("Category", a.PrimaryGenreName)
	line("Age rating", a.ContentAdvisoryRating)
	if n, err := strconv.ParseInt(a.FileSizeBytes, 10, 64); err == nil && n > 0 {
		line("Size", fmt.Sprintf("%.0f MB", float64(n)/(1<<20)))
	}
	line("Requires", minOS(a))
	line("First released", dateOnly(a.ReleaseDate, "", ""))
	line("Store page", a.TrackViewURL)

	if s := strings.TrimSpace(a.ReleaseNotes); s != "" {
		fmt.Fprintf(&b, "\n## What's new\n\n%s\n", s)
	}
	if s := strings.TrimSpace(a.Description); s != "" {
		fmt.Fprintf(&b, "\n## Description\n\n%s\n", s)
	}

	switch {
	case reviewsFailed:
		b.WriteString("\n## Reviews\n\nnote: the reviews feed failed; only the listing is shown.\n")
	case len(reviews) == 0:
		fmt.Fprintf(&b, "\n## Reviews\n\nNo written reviews in the %s store.\n", strings.ToUpper(country))
	default:
		fmt.Fprintf(&b, "\n## Reviews (latest %d in the %s store)\n", len(reviews), strings.ToUpper(country))
		for _, r := range reviews {
			stars, _ := strconv.Atoi(r.Stars)
			stars = min(max(stars, 0), 5)
			fmt.Fprintf(&b, "\n- %s **%s** by %s", strings.Repeat("★", stars)+strings.Repeat("☆", 5-stars), r.Title, r.Author)
			if d := dateOnly(r.Date, "", ""); d != "" {
				fmt.Fprintf(&b, " · %s", d)
			}
			if r.Version != "" {
				fmt.Fprintf(&b, " · v%s", r.Version)
			}
			if v, _ := strconv.Atoi(r.Votes); v > 0 {
				fmt.Fprintf(&b, " · %d helpful", v)
			}
			if body := strings.TrimSpace(r.Body); body != "" {
				fmt.Fprintf(&b, "\n  %s", strings.ReplaceAll(body, "\n", "\n  "))
			}
			b.WriteString("\n")
		}
	}
	return b.String()
}

func minOS(a app) string {
	if a.MinimumOSVersion == "" {
		return ""
	}
	if a.Kind == "mac-software" {
		return "macOS " + a.MinimumOSVersion
	}
	return "iOS " + a.MinimumOSVersion
}

// dateOnly keeps the YYYY-MM-DD of an RFC 3339 time, wrapped in pre and post.
func dateOnly(s, pre, post string) string {
	if len(s) < 10 {
		return ""
	}
	if _, err := time.Parse(time.DateOnly, s[:10]); err != nil {
		return ""
	}
	return pre + s[:10] + post
}

func groupThousands(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// retryBaseDelay is the first backoff before a retry; zero means the httpx default.
// A var so the tests can shorten it (see main_test.go).
var retryBaseDelay time.Duration
