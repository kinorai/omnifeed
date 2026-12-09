package youtube

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/kinorai/omnifeed/internal/domain"
	"github.com/kinorai/omnifeed/internal/httpx"
)

// Comments come from the YouTube Data API v3 (commentThreads.list), which needs
// an API key. One page of up to 100 threads costs 1 quota unit of the key's
// 10,000 a day. https://developers.google.com/youtube/v3/docs/commentThreads/list
const (
	// DefaultComments is how many top-level comments a video page carries
	// when the caller passes no max_comments.
	DefaultComments = 20
	// MaxComments caps max_comments at one API page, 1 quota unit. The
	// comments sit before the transcript, so a longer list would push the
	// transcript past the default max_chars.
	MaxComments = 100
	// repliesPerComment is how many replies each comment keeps: the creator's
	// first, then the most liked. Counted in, replies took the budget: a live
	// page of 20 comments showed 4 threads, padded with one-word replies.
	repliesPerComment = 2
	// pageSize is the API's own maxResults ceiling.
	pageSize = 100
	// bodyLimit bounds one API response.
	bodyLimit = 8 << 20
)

const defaultAPIBase = "https://www.googleapis.com/youtube/v3"

// comment is one rendered comment: a top-level comment or a reply.
type comment struct {
	author    string
	creator   bool // written by the video's own channel
	likes     int
	published time.Time
	text      string
	replies   []comment
}

// commentList is what the API returned for a video.
type commentList struct {
	threads []comment
	more    bool // the API had more threads than were read
}

// apiThreads is the part of a commentThreads.list response the engine reads.
type apiThreads struct {
	NextPageToken string `json:"nextPageToken"`
	Items         []struct {
		Snippet struct {
			TopLevelComment apiComment `json:"topLevelComment"`
		} `json:"snippet"`
		Replies struct {
			Comments []apiComment `json:"comments"`
		} `json:"replies"`
	} `json:"items"`
}

type apiComment struct {
	Snippet struct {
		AuthorDisplayName string `json:"authorDisplayName"`
		AuthorChannelID   struct {
			Value string `json:"value"`
		} `json:"authorChannelId"`
		TextDisplay string    `json:"textDisplay"`
		LikeCount   int       `json:"likeCount"`
		PublishedAt time.Time `json:"publishedAt"`
	} `json:"snippet"`
}

// apiError is the API's error body. The reason names the failure:
// commentsDisabled, quotaExceeded, keyInvalid, videoNotFound...
type apiError struct {
	Error struct {
		Message string `json:"message"`
		Errors  []struct {
			Reason string `json:"reason"`
		} `json:"errors"`
	} `json:"error"`
}

// errCommentsDisabled is the API's answer for a video whose owner turned
// comments off: a fact about the video, not a failure.
var errCommentsDisabled = errors.New("comments are turned off for this video")

// comments reads up to limit top-level comments of video id, one API page
// (limit <= pageSize), each with its best replies. order is the API's
// "relevance" or "time". channelID is the video's channel, to mark the
// creator's comments.
func (e *Engine) comments(ctx context.Context, id, channelID, order string, limit int) (commentList, error) {
	q := url.Values{}
	q.Set("part", "snippet,replies")
	q.Set("videoId", id)
	q.Set("order", order)
	q.Set("textFormat", "plainText")
	q.Set("maxResults", strconv.Itoa(min(pageSize, limit)))
	page, err := e.commentPage(ctx, q)
	if err != nil {
		return commentList{}, err
	}
	list := commentList{more: page.NextPageToken != ""}
	for _, it := range page.Items {
		c := toComment(it.Snippet.TopLevelComment, channelID)
		for _, r := range it.Replies.Comments {
			c.replies = append(c.replies, toComment(r, channelID))
		}
		c.replies = bestReplies(c.replies)
		list.threads = append(list.threads, c)
	}
	return list, nil
}

// bestReplies keeps repliesPerComment replies: the creator's first, then the
// most liked.
func bestReplies(rs []comment) []comment {
	slices.SortStableFunc(rs, func(a, b comment) int {
		if a.creator != b.creator {
			if a.creator {
				return -1
			}
			return 1
		}
		return b.likes - a.likes
	})
	return rs[:min(len(rs), repliesPerComment)]
}

// commentPage calls commentThreads.list once. The key travels in the
// X-Goog-Api-Key header, so it never shows in a URL, an error or a trace.
func (e *Engine) commentPage(ctx context.Context, q url.Values) (apiThreads, error) {
	headers := map[string]string{"Accept": "application/json", "X-Goog-Api-Key": e.apiKey}
	resp, err := e.client.DoRetry(ctx, http.MethodGet, e.apiBase+"/commentThreads?"+q.Encode(), nil, headers, httpx.RetryConfig{})
	if err != nil {
		return apiThreads{}, httpx.ClassifyClientError(err, domain.KindUpstreamError)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, bodyLimit))
	if err != nil {
		return apiThreads{}, httpx.ClassifyClientError(err, domain.KindUpstreamError)
	}
	if resp.StatusCode != http.StatusOK {
		var ae apiError
		_ = json.Unmarshal(raw, &ae)
		reason := ""
		if len(ae.Error.Errors) > 0 {
			reason = ae.Error.Errors[0].Reason
		}
		if reason == "commentsDisabled" {
			return apiThreads{}, errCommentsDisabled
		}
		kind := domain.KindForStatus(resp.StatusCode)
		if reason == "quotaExceeded" {
			kind = domain.KindHTTP429
		}
		return apiThreads{}, &domain.FetchError{
			Kind: kind, StatusCode: resp.StatusCode,
			Err: fmt.Errorf("youtube comments api returned %d %s: %s", resp.StatusCode, reason, ae.Error.Message),
		}
	}
	var page apiThreads
	if err := json.Unmarshal(raw, &page); err != nil {
		return apiThreads{}, &domain.FetchError{Kind: domain.KindBadResponse, Err: fmt.Errorf("parse comments: %w", err)}
	}
	return page, nil
}

func toComment(c apiComment, channelID string) comment {
	s := c.Snippet
	return comment{
		author:    s.AuthorDisplayName,
		creator:   channelID != "" && s.AuthorChannelID.Value == channelID,
		likes:     s.LikeCount,
		published: s.PublishedAt,
		text:      s.TextDisplay,
	}
}

// timestampPattern finds a time a viewer quotes: m:ss or h:mm:ss.
var timestampPattern = regexp.MustCompile(`\b(?:(\d{1,2}):)?(\d{1,2}):(\d{2})\b`)

// timestamps returns the times text quotes that fall inside a video of length
// d, in order, each once.
func timestamps(text string, d time.Duration) []time.Duration {
	var out []time.Duration
	seen := map[time.Duration]bool{}
	for _, m := range timestampPattern.FindAllStringSubmatch(text, -1) {
		h, _ := strconv.Atoi(m[1])
		mins, _ := strconv.Atoi(m[2])
		secs, _ := strconv.Atoi(m[3])
		if secs >= 60 || (m[1] != "" && mins >= 60) {
			continue
		}
		t := time.Duration(h)*time.Hour + time.Duration(mins)*time.Minute + time.Duration(secs)*time.Second
		if t > d || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}
