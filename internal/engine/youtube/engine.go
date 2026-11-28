// Package youtube implements the YouTube engine. It renders a video URL as its
// details (title, channel, date, length, views, description) and its transcript,
// read through the kkdai/youtube library from YouTube's own player and caption
// endpoints.
//
// The browser path rendered a watch page as player menus in the egress IP's
// language ("Réactiver le son", "Partager"), with no description or transcript,
// and reported it as a success (benchmark of 2026-11-28). The library read the
// same 3.5-hour video's details in 1.4 s and its 5,761 transcript segments in
// 0.4 s from the same IP.
package youtube

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	yt "github.com/kkdai/youtube/v2"

	"github.com/kinorai/omnifeed/internal/domain"
	"github.com/kinorai/omnifeed/internal/httpx"
)

const (
	defaultTimeout = 45 * time.Second // wall-clock budget per crawl
	// paragraphSpan groups transcript segments into one timestamped paragraph
	// per minute: a 3.5-hour talk reads as ~210 lines instead of 5,761.
	paragraphSpan = time.Minute
)

// idPattern is a YouTube video id.
var idPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)

// source is what the engine needs from YouTube; the library implements it and
// tests fake it.
type source interface {
	video(ctx context.Context, id string) (*yt.Video, error)
	transcript(ctx context.Context, v *yt.Video, lang string) (yt.VideoTranscript, error)
}

// library adapts kkdai/youtube's Client to source. A yt.Client writes its
// consent cookie and visitor id into its own fields without a lock, so each call
// gets its own client: one shared across concurrent crawls is a data race.
type library struct{ http *http.Client }

func (l library) video(ctx context.Context, id string) (*yt.Video, error) {
	return (&yt.Client{HTTPClient: l.http}).GetVideoContext(ctx, id)
}

func (l library) transcript(ctx context.Context, v *yt.Video, lang string) (yt.VideoTranscript, error) {
	return (&yt.Client{HTTPClient: l.http}).GetTranscriptCtx(ctx, v, lang)
}

// Engine implements domain.Engine for YouTube video URLs.
type Engine struct {
	src     source
	limiter httpx.Limiter
	timeout time.Duration
	logger  *slog.Logger
}

// Config configures a YouTube Engine.
type Config struct {
	HTTP    *http.Client // the shared outbound client (SSRF guard, tracing)
	Limiter httpx.Limiter
	Timeout time.Duration // wall-clock budget per crawl; defaults to defaultTimeout
	Logger  *slog.Logger
}

// New returns a YouTube Engine configured per cfg.
func New(cfg Config) *Engine {
	return newEngine(library{http: cfg.HTTP}, cfg)
}

func newEngine(src source, cfg Config) *Engine {
	if cfg.Timeout == 0 {
		cfg.Timeout = defaultTimeout
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &Engine{src: src, limiter: cfg.Limiter, timeout: cfg.Timeout, logger: cfg.Logger}
}

// Name returns the engine identifier ("youtube").
func (*Engine) Name() string { return "youtube" }

// Matches claims single-video URLs: watch?v=, youtu.be/, /shorts/, /live/ and
// /embed/. Channels, playlists, search and the home page fall through to the
// generic fallback.
func (*Engine) Matches(rawURL string) bool {
	_, ok := videoID(rawURL)
	return ok
}

// videoID returns the video id rawURL points at.
func videoID(rawURL string) (string, bool) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", false
	}
	host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	var id string
	switch host {
	case "youtu.be":
		id = strings.Trim(u.Path, "/")
	case "youtube.com", "m.youtube.com", "youtube-nocookie.com":
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		switch {
		case len(parts) == 1 && parts[0] == "watch":
			id = u.Query().Get("v")
		case len(parts) == 2 && (parts[0] == "shorts" || parts[0] == "live" || parts[0] == "embed"):
			id = parts[1]
		}
	}
	return id, idPattern.MatchString(id)
}

// Crawl renders the video's details and transcript. A video without a
// transcript still renders, with a note. Every failure is final: the browser
// path renders a watch page as player menus that read as a success.
func (e *Engine) Crawl(ctx context.Context, rawURL string, _ domain.EngineOptions) (domain.Document, error) {
	id, ok := videoID(rawURL)
	if !ok {
		return domain.Document{}, fmt.Errorf("unsupported youtube url: %s", rawURL)
	}
	ctx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	if e.limiter != nil {
		release, lerr := e.limiter.Acquire(ctx, e.Name(), "https://www.youtube.com")
		if lerr != nil {
			return domain.Document{}, httpx.ClassifyClientError(lerr, domain.KindError)
		}
		defer release()
	}

	v, err := e.src.video(ctx, id)
	if err != nil {
		return domain.Document{}, domain.NoFallback(classify(ctx, err))
	}

	meta := map[string]string{"video_id": id, "duration_s": strconv.Itoa(int(v.Duration.Seconds()))}
	lang, auto := transcriptLanguage(v.CaptionTracks)
	var tr yt.VideoTranscript
	var trNote string
	if lang == "" {
		trNote = "This video has no captions, so no transcript."
	} else if tr, err = e.src.transcript(ctx, v, lang); err != nil {
		if transient(ctx, err) {
			// A page without its transcript would sit in the response cache for
			// its whole TTL; an error lets the next read try again.
			return domain.Document{}, domain.NoFallback(classify(ctx, err))
		}
		if !errors.Is(err, yt.ErrTranscriptDisabled) {
			e.logger.WarnContext(ctx, "youtube transcript failed, details served without it", "id", id, "err", err)
			meta["transcript_error"] = err.Error()
		}
		trNote = "The transcript could not be read; only the details are shown."
		tr = nil
	}
	if len(tr) > 0 {
		meta["transcript_lang"] = lang
		meta["transcript_segments"] = strconv.Itoa(len(tr))
	}
	return e.document(render(v, tr, lang, auto, trNote), rawURL, meta), nil
}

// transcriptLanguage picks the track to read: the auto-generated one, which
// follows the spoken language, else the first track. auto reports which.
func transcriptLanguage(tracks []yt.CaptionTrack) (lang string, auto bool) {
	for _, t := range tracks {
		if t.Kind == "asr" {
			return t.LanguageCode, true
		}
	}
	if len(tracks) > 0 {
		return tracks[0].LanguageCode, false
	}
	return "", false
}

// transient reports whether a transcript failure is worth retrying later: a
// rate limit, a bot check or the crawl budget running out.
func transient(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, yt.ErrRateLimited) || errors.Is(err, yt.ErrBotCheck)
}

// classify maps a library error onto the failure taxonomy.
func classify(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return httpx.ClassifyClientError(ctx.Err(), domain.KindTimeout)
	}
	var ps *yt.ErrPlayabiltyStatus
	switch {
	case errors.Is(err, yt.ErrVideoPrivate), errors.As(err, &ps) && ps.Status == "ERROR":
		// Private, or removed ("This video is unavailable"): the video is not
		// there. Other statuses (UNPLAYABLE for members-only or region-blocked,
		// LIVE_STREAM_OFFLINE for a premiere) are videos we cannot read.
		return &domain.FetchError{Kind: domain.KindNotFound, Err: err}
	case errors.As(err, &ps) && ps.Status == "LOGIN_REQUIRED":
		return &domain.FetchError{Kind: domain.KindBotBlock, Err: err}
	case errors.Is(err, yt.ErrRateLimited):
		return &domain.FetchError{Kind: domain.KindHTTP429, Err: err}
	case errors.Is(err, yt.ErrBotCheck), errors.Is(err, yt.ErrLoginRequired):
		return &domain.FetchError{Kind: domain.KindBotBlock, Err: err}
	}
	return &domain.FetchError{Kind: domain.KindUpstreamError, Err: err}
}

func (e *Engine) document(content, source string, extra map[string]string) domain.Document {
	meta := map[string]string{
		"source":              source,
		"status_code":         "200",
		domain.ContentTypeKey: domain.ContentTypeMarkdown,
	}
	maps.Copy(meta, extra)
	e.logger.Info("youtube crawl complete", "source", source, "bytes", len(content))
	return domain.Document{PageContent: content, Metadata: meta}
}

// render writes the video as markdown: details, description, then the
// transcript in one timestamped paragraph per minute.
func render(v *yt.Video, tr yt.VideoTranscript, lang string, auto bool, note string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", v.Title)
	if v.Author != "" {
		fmt.Fprintf(&b, "- Channel: %s\n", v.Author)
	}
	if !v.PublishDate.IsZero() {
		fmt.Fprintf(&b, "- Published: %s\n", v.PublishDate.Format(time.DateOnly))
	}
	if v.Duration > 0 {
		fmt.Fprintf(&b, "- Length: %s\n", clock(v.Duration))
	}
	if v.Views > 0 {
		fmt.Fprintf(&b, "- Views: %s\n", groupThousands(v.Views))
	}
	fmt.Fprintf(&b, "- URL: https://www.youtube.com/watch?v=%s\n", v.ID)
	if d := strings.TrimSpace(v.Description); d != "" {
		fmt.Fprintf(&b, "\n## Description\n\n%s\n", d)
	}
	if len(tr) == 0 {
		fmt.Fprintf(&b, "\n## Transcript\n\nnote: %s\n", note)
		return b.String()
	}
	kind := "captions"
	if auto {
		kind = "auto-generated"
	}
	fmt.Fprintf(&b, "\n## Transcript (%s, %s)\n", lang, kind)
	var para []string
	var paraStart int
	flush := func() {
		if len(para) > 0 {
			fmt.Fprintf(&b, "\n[%s] %s\n", clock(time.Duration(paraStart)*time.Millisecond), strings.Join(para, " "))
			para = para[:0]
		}
	}
	for _, s := range tr {
		text := strings.Join(strings.Fields(s.Text), " ")
		if text == "" {
			continue
		}
		if len(para) > 0 && time.Duration(s.StartMs-paraStart)*time.Millisecond >= paragraphSpan {
			flush()
		}
		if len(para) == 0 {
			paraStart = s.StartMs
		}
		para = append(para, text)
	}
	flush()
	return b.String()
}

// clock formats d as m:ss or h:mm:ss.
func clock(d time.Duration) string {
	s := int(d.Round(time.Second).Seconds())
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s%3600/60, s%60)
	}
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

func groupThousands(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}
