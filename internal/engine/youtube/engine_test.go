package youtube

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	yt "github.com/kkdai/youtube/v2"

	"github.com/kinorai/omnifeed/internal/domain"
)

func TestVideoID(t *testing.T) {
	for _, tc := range []struct {
		url, id string
		ok      bool
	}{
		{"https://www.youtube.com/watch?v=7xTGNNLPyMI", "7xTGNNLPyMI", true},
		{"https://youtube.com/watch?v=7xTGNNLPyMI&t=120s&list=PL1", "7xTGNNLPyMI", true},
		{"https://m.youtube.com/watch?v=7xTGNNLPyMI", "7xTGNNLPyMI", true},
		{"https://youtu.be/7xTGNNLPyMI?si=abc", "7xTGNNLPyMI", true},
		{"https://www.youtube.com/shorts/aBcDeFgHiJ0", "aBcDeFgHiJ0", true},
		{"https://www.youtube.com/live/aBcDeFgHiJ0?feature=share", "aBcDeFgHiJ0", true},
		{"https://www.youtube-nocookie.com/embed/7xTGNNLPyMI", "7xTGNNLPyMI", true},
		{"https://www.youtube.com/@AndrejKarpathy", "", false},
		{"https://www.youtube.com/playlist?list=PL1", "", false},
		{"https://www.youtube.com/watch?v=short", "", false},
		{"https://www.youtube.com/", "", false},
		{"https://notyoutube.com/watch?v=7xTGNNLPyMI", "", false},
	} {
		id, ok := videoID(tc.url)
		if ok != tc.ok || (ok && id != tc.id) {
			t.Errorf("videoID(%q) = %q, %v; want %q, %v", tc.url, id, ok, tc.id, tc.ok)
		}
	}
}

// fakeSource serves one video and its transcript, or the errors set on it.
type fakeSource struct {
	vid       *yt.Video
	videoErr  error
	tr        yt.VideoTranscript
	trErr     error
	askedLang string
}

func (f *fakeSource) video(context.Context, string) (*yt.Video, error) { return f.vid, f.videoErr }

func (f *fakeSource) transcript(_ context.Context, _ *yt.Video, lang string) (yt.VideoTranscript, error) {
	f.askedLang = lang
	return f.tr, f.trErr
}

func talk() *yt.Video {
	return &yt.Video{
		ID: "7xTGNNLPyMI", Title: "Deep Dive into LLMs", Author: "Andrej Karpathy",
		Views: 11139721, Duration: 3*time.Hour + 31*time.Minute + 23*time.Second,
		PublishDate: time.Date(2025, 2, 5, 0, 0, 0, 0, time.UTC),
		Description: "A general audience deep dive.",
		CaptionTracks: []yt.CaptionTrack{
			{LanguageCode: "de", Kind: ""},
			{LanguageCode: "en", Kind: "asr"},
		},
	}
}

const watch = "https://www.youtube.com/watch?v=7xTGNNLPyMI"

func TestCrawlDetailsAndTranscript(t *testing.T) {
	src := &fakeSource{vid: talk(), tr: yt.VideoTranscript{
		{Text: "hi everyone", StartMs: 0},
		{Text: "so I've wanted\nto make this", StartMs: 2000},
		{Text: "a minute later", StartMs: 61000},
		{Text: "   ", StartMs: 62000},
		{Text: "an hour in", StartMs: 3_600_000},
	}}
	doc, err := newEngine(src, Config{}).Crawl(context.Background(), watch, domain.EngineOptions{})
	if err != nil {
		t.Fatalf("Crawl: %v", err)
	}
	for _, want := range []string{
		"# Deep Dive into LLMs",
		"- Channel: Andrej Karpathy",
		"- Published: 2025-02-05",
		"- Length: 3:31:23",
		"- Views: 11,139,721",
		"## Description\n\nA general audience deep dive.",
		"## Transcript (en, auto-generated)",
		"[0:00] hi everyone so I've wanted to make this\n",
		"[1:01] a minute later\n",
		"[1:00:00] an hour in\n",
	} {
		if !strings.Contains(doc.PageContent, want) {
			t.Errorf("content lacks %q:\n%s", want, doc.PageContent)
		}
	}
	if src.askedLang != "en" {
		t.Errorf("transcript language = %q, want the auto-generated track's (en)", src.askedLang)
	}
	if doc.Metadata["transcript_segments"] != "5" || doc.Metadata["duration_s"] != "12683" ||
		doc.Metadata[domain.ContentTypeKey] != domain.ContentTypeMarkdown {
		t.Errorf("meta = %v", doc.Metadata)
	}
}

// Without an auto-generated track the first caption track is read.
func TestTranscriptLanguage(t *testing.T) {
	if lang, auto := transcriptLanguage([]yt.CaptionTrack{{LanguageCode: "fr"}, {LanguageCode: "en"}}); lang != "fr" || auto {
		t.Errorf("= %q, %v; want fr, false", lang, auto)
	}
	if lang, _ := transcriptLanguage(nil); lang != "" {
		t.Errorf("no tracks = %q, want empty", lang)
	}
}

// A video without a usable transcript still renders its details.
func TestCrawlWithoutTranscript(t *testing.T) {
	for name, src := range map[string]*fakeSource{
		"no captions": {vid: &yt.Video{ID: "7xTGNNLPyMI", Title: "Silent"}},
		"disabled":    {vid: talk(), trErr: yt.ErrTranscriptDisabled},
		"failed":      {vid: talk(), trErr: errors.New("boom")},
	} {
		doc, err := newEngine(src, Config{}).Crawl(context.Background(), watch, domain.EngineOptions{})
		if err != nil {
			t.Fatalf("%s: Crawl: %v", name, err)
		}
		if !strings.Contains(doc.PageContent, "## Transcript\n\nnote: ") || doc.Metadata["transcript_segments"] != "" {
			t.Errorf("%s: content:\n%s\nmeta %v", name, doc.PageContent, doc.Metadata)
		}
		if (name == "failed") != (doc.Metadata["transcript_error"] != "") {
			t.Errorf("%s: transcript_error = %q", name, doc.Metadata["transcript_error"])
		}
	}
}

// A transient transcript failure is an error, not a details-only page the
// response cache would keep for its whole TTL.
func TestCrawlTransientTranscriptFailure(t *testing.T) {
	_, err := newEngine(&fakeSource{vid: talk(), trErr: yt.ErrRateLimited}, Config{}).Crawl(context.Background(), watch, domain.EngineOptions{})
	var fe *domain.FetchError
	if !errors.As(err, &fe) || fe.Kind != domain.KindHTTP429 {
		t.Fatalf("err = %v, want http_429", err)
	}
}

// Every video failure is final and typed: the browser path would render the
// watch page as player menus that read as a success.
func TestCrawlVideoErrors(t *testing.T) {
	for _, tc := range []struct {
		err  error
		kind domain.FailureKind
	}{
		{yt.ErrVideoPrivate, domain.KindNotFound},
		{&yt.ErrPlayabiltyStatus{Status: "ERROR", Reason: "This video is unavailable"}, domain.KindNotFound},
		{&yt.ErrPlayabiltyStatus{Status: "UNPLAYABLE", Reason: "Join this channel"}, domain.KindUpstreamError},
		{&yt.ErrPlayabiltyStatus{Status: "LOGIN_REQUIRED", Reason: "Sign in"}, domain.KindBotBlock},
		{yt.ErrRateLimited, domain.KindHTTP429},
		{yt.ErrBotCheck, domain.KindBotBlock},
		{errors.New("unexpected player response"), domain.KindUpstreamError},
	} {
		_, err := newEngine(&fakeSource{videoErr: tc.err}, Config{}).Crawl(context.Background(), watch, domain.EngineOptions{})
		var fe *domain.FetchError
		if !errors.As(err, &fe) || fe.Kind != tc.kind || !domain.IsNoFallback(err) {
			t.Errorf("%v: err = %v, want final %s", tc.err, err, tc.kind)
		}
	}
}
