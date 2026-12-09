// Package youtube implements the YouTube engine. It renders a video URL as its
// details (title, channel, date, length, views, description) and its transcript,
// read through the kkdai/youtube library from YouTube's own player and caption
// endpoints, and, when an API key is configured, its top comments from the
// YouTube Data API.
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
	"slices"
	"strconv"
	"strings"
	"time"

	yt "github.com/kkdai/youtube/v2"

	"github.com/kinorai/omnifeed/internal/domain"
	"github.com/kinorai/omnifeed/internal/httpx"
	"github.com/kinorai/omnifeed/internal/observability"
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

	client  *httpx.Client // the Data API client, for comments
	apiKey  string        // empty = no comments
	apiBase string
}

// Config configures a YouTube Engine.
type Config struct {
	HTTP    *http.Client // the shared outbound client (SSRF guard, tracing)
	Limiter httpx.Limiter
	Timeout time.Duration // wall-clock budget per crawl; defaults to defaultTimeout
	Logger  *slog.Logger

	// Client calls the YouTube Data API for comments; APIKey turns them on
	// (empty = details and transcript only). APIBase overrides the API root
	// in tests.
	Client  *httpx.Client
	APIKey  string
	APIBase string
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
	if cfg.APIBase == "" {
		cfg.APIBase = defaultAPIBase
	}
	return &Engine{
		src: src, limiter: cfg.Limiter, timeout: cfg.Timeout, logger: cfg.Logger,
		client: cfg.Client.WithUpstream("youtube", "comments"), apiKey: cfg.APIKey, apiBase: cfg.APIBase,
	}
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

// Crawl renders the video's details, top comments and transcript. A video
// without a transcript or comments still renders, with a note. Every failure
// of the video itself is final: the browser path renders a watch page as
// player menus that read as a success.
func (e *Engine) Crawl(ctx context.Context, rawURL string, opts domain.EngineOptions) (domain.Document, error) {
	id, ok := videoID(rawURL)
	if !ok {
		return domain.Document{}, fmt.Errorf("unsupported youtube url: %s", rawURL)
	}
	ctx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	// The www.youtube.com slot covers the player and caption calls only; it is
	// released before the comments, which go to the Data API.
	release := func() {}
	defer func() { release() }()
	if e.limiter != nil {
		r, lerr := e.limiter.Acquire(ctx, e.Name(), "https://www.youtube.com")
		if lerr != nil {
			return domain.Document{}, httpx.ClassifyClientError(lerr, domain.KindError)
		}
		release = r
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
	release()
	release = func() {}
	cs := e.readComments(ctx, v, opts, meta)
	return e.document(render(v, tr, lang, auto, trNote, cs), rawURL, meta), nil
}

// commentSection is what the page says about comments: the list, or why
// there is none. Empty when the server has no API key.
type commentSection struct {
	on    bool
	order string // "top" or "newest"
	list  commentList
	note  string
}

// readComments reads the video's comments when a key is configured. A failure
// never fails the page: it becomes a note. Only a transient one (a 5xx, a
// timeout) marks the page partial, so the response cache does not keep it; a
// used-up quota or a bad key would otherwise turn the cache off for every
// video and send each repeat read back to www.youtube.com.
func (e *Engine) readComments(ctx context.Context, v *yt.Video, opts domain.EngineOptions, meta map[string]string) commentSection {
	if e.apiKey == "" {
		return commentSection{}
	}
	limit := opts.YouTubeMaxComments
	if limit <= 0 {
		limit = DefaultComments
	}
	limit = min(limit, MaxComments)
	cs := commentSection{on: true, order: "top"}
	apiOrder := "relevance"
	if opts.YouTubeSort == "new" {
		cs.order, apiOrder = "newest", "time"
	}
	list, err := e.comments(ctx, v.ID, v.ChannelID, apiOrder, limit)
	switch {
	case errors.Is(err, errCommentsDisabled):
		cs.note = "Comments are turned off for this video."
	case err != nil:
		e.logger.WarnContext(ctx, "youtube comments failed, page served without them", "id", v.ID, "err", err)
		var fe *domain.FetchError
		if errors.As(err, &fe) && fe.Kind == domain.KindHTTP429 && fe.StatusCode != http.StatusTooManyRequests {
			cs.note = "Comments could not be read: the YouTube API quota is used up for today. The rest of the page is complete."
		} else {
			cs.note = "Comments could not be read. The rest of the page is complete."
		}
		if transientComments(ctx, err) {
			meta[domain.PartialKey] = "true"
			meta[domain.PartialReasonKey] = observability.Reason(err)
		}
	default:
		cs.list = list
		meta["comments"] = strconv.Itoa(len(list.threads))
	}
	return cs
}

// transientComments reports whether a comments failure may clear on the next
// read: the crawl budget ran out, or the API or the network failed (5xx, no
// response), or the API rate-limited the key for a moment (a real 429). The
// other 4xx (a 403 quotaExceeded, a bad key) last hours.
func transientComments(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return true
	}
	if fe, ok := errors.AsType[*domain.FetchError](err); ok {
		return fe.StatusCode == 0 || fe.StatusCode == http.StatusTooManyRequests || fe.StatusCode >= 500
	}
	return true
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

// render writes the video as markdown: details, description, the top
// comments, then the transcript in one timestamped paragraph per minute. The
// comments come before the transcript so that max_chars, which cuts a long
// transcript, never drops them. A paragraph a comment quotes a time from ends
// with the ids of those comments.
func render(v *yt.Video, tr yt.VideoTranscript, lang string, auto bool, note string, cs commentSection) string {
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
	pointers := renderComments(&b, cs, v.Duration)
	if len(tr) == 0 {
		fmt.Fprintf(&b, "\n## Transcript\n\nnote: %s\n", note)
		return b.String()
	}
	kind := "captions"
	if auto {
		kind = "auto-generated"
	}
	fmt.Fprintf(&b, "\n## Transcript (%s, %s)\n", lang, kind)
	paras := paragraphs(tr)
	for i, p := range paras {
		fmt.Fprintf(&b, "\n[%s] %s", clock(p.start), p.text)
		// The first paragraph also takes the times before the transcript starts.
		start, end := p.start, time.Duration(1<<63-1)
		if i == 0 {
			start = 0
		}
		if i+1 < len(paras) {
			end = paras[i+1].start
		}
		var ids []string
		for _, ptr := range pointers {
			if ptr.at >= start && ptr.at < end && !slices.Contains(ids, ptr.id) {
				ids = append(ids, ptr.id)
			}
		}
		if len(ids) > 0 {
			fmt.Fprintf(&b, " (comments %s point here)", strings.Join(ids, ", "))
		}
		b.WriteString("\n")
	}
	return b.String()
}

// paragraph is one transcript paragraph: about a minute of speech.
type paragraph struct {
	start time.Duration
	text  string
}

// paragraphs groups transcript segments into one paragraph per paragraphSpan.
func paragraphs(tr yt.VideoTranscript) []paragraph {
	var out []paragraph
	var para []string
	var paraStart int
	flush := func() {
		if len(para) > 0 {
			out = append(out, paragraph{start: time.Duration(paraStart) * time.Millisecond, text: strings.Join(para, " ")})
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
	return out
}

// pointer is a time a comment quotes.
type pointer struct {
	id string
	at time.Duration
}

// renderComments writes the comments section and returns the times the
// comments quote. Each comment gets an id (c1, c2...) the transcript refers to.
func renderComments(b *strings.Builder, cs commentSection, length time.Duration) []pointer {
	if !cs.on {
		return nil
	}
	if cs.note != "" {
		fmt.Fprintf(b, "\n## Comments\n\nnote: %s\n", cs.note)
		return nil
	}
	n := len(cs.list.threads)
	if n == 0 {
		b.WriteString("\n## Comments\n\nThis video has no comments.\n")
		return nil
	}
	more := ""
	if cs.list.more {
		more = ", more on YouTube"
	}
	fmt.Fprintf(b, "\n## Comments (%s, %d shown%s)\n\n", cs.order, n, more)
	var pointers []pointer
	id := 0
	write := func(c comment, indent string) {
		id++
		cid := "c" + strconv.Itoa(id)
		fmt.Fprintf(b, "%s- **%s** %s", indent, cid, c.author)
		if c.creator {
			b.WriteString(" [creator]")
		}
		fmt.Fprintf(b, " · %s likes", groupThousands(c.likes))
		if !c.published.IsZero() {
			fmt.Fprintf(b, " · %s", c.published.Format(time.DateOnly))
		}
		fmt.Fprintf(b, " — %s\n", strings.Join(strings.Fields(c.text), " "))
		for _, t := range timestamps(c.text, length) {
			pointers = append(pointers, pointer{id: cid, at: t})
		}
	}
	for _, c := range cs.list.threads {
		write(c, "")
		for _, r := range c.replies {
			write(r, "  ")
		}
	}
	return pointers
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
