package appstore

import (
	"bytes"
	"encoding/json"
)

// --- Catalog API wire shapes (itunes.apple.com/lookup) ---

type lookupResponse struct {
	Results []app `json:"results"`
}

type app struct {
	Kind                      string  `json:"kind"` // "software" or "mac-software"
	TrackName                 string  `json:"trackName"`
	ArtistName                string  `json:"artistName"`
	FormattedPrice            string  `json:"formattedPrice"`
	AverageUserRating         float64 `json:"averageUserRating"`
	UserRatingCount           int     `json:"userRatingCount"`
	Version                   string  `json:"version"`
	CurrentVersionReleaseDate string  `json:"currentVersionReleaseDate"`
	ReleaseDate               string  `json:"releaseDate"`
	ReleaseNotes              string  `json:"releaseNotes"`
	Description               string  `json:"description"`
	PrimaryGenreName          string  `json:"primaryGenreName"`
	ContentAdvisoryRating     string  `json:"contentAdvisoryRating"`
	FileSizeBytes             string  `json:"fileSizeBytes"`
	MinimumOSVersion          string  `json:"minimumOsVersion"`
	TrackViewURL              string  `json:"trackViewUrl"`
}

// --- Customer-reviews feed wire shapes (rss/customerreviews/.../json) ---
// Every field is an object with the value under "label".

type label struct {
	Label string `json:"label"`
}

// Entry is an array, except for an app with exactly one review, where the feed
// writes the lone entry as an object; an app with none has no entry at all.
type reviewFeed struct {
	Feed struct {
		Entry json.RawMessage `json:"entry"`
	} `json:"feed"`
}

type entry struct {
	Author struct {
		Name label `json:"name"`
	} `json:"author"`
	Title   label `json:"title"`
	Content label `json:"content"`
	Rating  label `json:"im:rating"`
	Version label `json:"im:version"`
	VoteSum label `json:"im:voteSum"`
	Updated label `json:"updated"`
}

// entries decodes Entry in either shape.
func (f reviewFeed) entries() ([]entry, error) {
	raw := bytes.TrimSpace(f.Feed.Entry)
	switch {
	case len(raw) == 0 || bytes.Equal(raw, []byte("null")):
		return nil, nil
	case raw[0] == '{':
		var one entry
		err := json.Unmarshal(raw, &one)
		return []entry{one}, err
	default:
		var many []entry
		err := json.Unmarshal(raw, &many)
		return many, err
	}
}

// review is one written review as the engine renders it.
type review struct {
	Title, Author, Stars, Version, Date, Votes, Body string
}
