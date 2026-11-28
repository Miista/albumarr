// Package soulsync hands playlists to SoulSync (github.com/Nezreka/SoulSync), which
// does everything after that: matching, downloading, tagging, filing and syncing.
// albumarr only reads a pasted link, saves it in SoulSync as a mirrored playlist,
// starts SoulSync's pipeline for it once, and later asks whether every track is in
// the library.
//
// These are the routes SoulSync's own web UI uses, not its documented /api/v1,
// which cannot import a playlist by link. They can change with a SoulSync release,
// so they are all here, behind one small client, and the image should be pinned.
package soulsync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Sources a link can come from: the names SoulSync's own link detection gives them
// (see web/static/vendor/soulsync-url-detect.js), which are also the mirror's source.
const (
	SpotifyPublic = "spotify_public"
	ITunesLink    = "itunes_link"
	Deezer        = "deezer"
	YouTube       = "youtube"
)

// ValidSource reports whether s is a source albumarr can hand to SoulSync.
func ValidSource(s string) bool {
	switch s {
	case SpotifyPublic, ITunesLink, Deezer, YouTube:
		return true
	}
	return false
}

var (
	// ErrNotConfigured means there is no SoulSync URL or API key.
	ErrNotConfigured = errors.New("soulsync: not configured")
	// ErrBadLink means the link or ID cannot be sent, before SoulSync is asked.
	ErrBadLink = errors.New("soulsync: unsupported link")
	// ErrNotPlaylist means the link is an album or a track, not a playlist.
	ErrNotPlaylist = errors.New("soulsync: not a playlist")
	// ErrBusy means SoulSync is already running a playlist pipeline.
	ErrBusy = errors.New("soulsync: a playlist pipeline is already running")
	// ErrUnavailable means SoulSync could not be reached or answered with a fault.
	ErrUnavailable = errors.New("soulsync: unavailable")
)

// RejectedError is SoulSync turning a link down, in its own words, which are meant
// for the person who pasted it.
type RejectedError struct{ Message string }

func (e *RejectedError) Error() string { return "soulsync: " + e.Message }

// Track is one track of a playlist, in the shape SoulSync's mirror takes.
type Track struct {
	TrackName     string          `json:"track_name"`
	ArtistName    string          `json:"artist_name"`
	AlbumName     string          `json:"album_name"`
	DurationMS    int64           `json:"duration_ms"`
	ImageURL      string          `json:"image_url,omitempty"`
	SourceTrackID string          `json:"source_track_id"`
	ExtraData     json.RawMessage `json:"extra_data,omitempty"`
}

// Playlist is a link as SoulSync read it.
type Playlist struct {
	Source string  `json:"source"`
	Key    string  `json:"key"` // the mirror's source_playlist_id: SoulSync's url_hash, or Deezer's ID
	Name   string  `json:"name"`
	Owner  string  `json:"owner"`
	Image  string  `json:"image"`
	URL    string  `json:"url"`
	Tracks []Track `json:"tracks"`
}

// Status is where a mirrored playlist's tracks are, by SoulSync's track status
// (in_library, wishlisted, needs_match, missing, unchecked).
type Status struct {
	Counts map[string]int
}

// Total is how many tracks the playlist has.
func (s Status) Total() int {
	n := 0
	for _, c := range s.Counts {
		n += c
	}
	return n
}

// Complete reports whether nothing is still on its way: every track is in the
// library or needs a match by hand, which no amount of waiting fixes.
func (s Status) Complete() bool {
	return s.Total() > 0 && s.Counts["unchecked"]+s.Counts["missing"]+s.Counts["wishlisted"] == 0
}

// Reading a link can take long: a big Deezer playlist resolves every album for its
// track numbers. Everything else is quick.
const (
	readTimeout  = 3 * time.Minute
	writeTimeout = 30 * time.Second
	maxBody      = 16 << 20
)

// Client talks to one SoulSync.
type Client struct {
	base string
	key  string
	http *http.Client
}

// New returns a client for SoulSync at base, with an API key from SoulSync's
// Settings → SoulSync API. Saving a playlist is a write, so it must not be a read
// key. With either missing the client is not configured and every call says so.
func New(base, key string) *Client {
	return &Client{base: strings.TrimRight(strings.TrimSpace(base), "/"), key: strings.TrimSpace(key), http: &http.Client{}}
}

// Enabled reports whether a SoulSync is configured.
func (c *Client) Enabled() bool { return c != nil && c.base != "" && c.key != "" }

var deezerID = regexp.MustCompile(`^\d{1,20}$`)

// Resolve reads a playlist link through SoulSync. source is what the page's link
// detection said; id is only used for Deezer, whose route takes the ID.
func (c *Client) Resolve(ctx context.Context, source, link, id string) (Playlist, error) {
	if !c.Enabled() {
		return Playlist{}, ErrNotConfigured
	}
	link = strings.TrimSpace(link)
	if len(link) > 2000 {
		return Playlist{}, ErrBadLink
	}
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	var raw map[string]any
	var err error
	switch source {
	case SpotifyPublic:
		err = c.call(ctx, http.MethodPost, "/api/spotify/parse-public", map[string]string{"url": link}, &raw)
	case ITunesLink:
		err = c.call(ctx, http.MethodPost, "/api/itunes-link/parse", map[string]string{"url": link}, &raw)
	case YouTube:
		err = c.call(ctx, http.MethodPost, "/api/youtube/parse", map[string]string{"url": link}, &raw)
	case Deezer:
		if !deezerID.MatchString(id) {
			return Playlist{}, ErrBadLink
		}
		err = c.call(ctx, http.MethodGet, "/api/deezer/playlist/"+id, nil, &raw)
	default:
		return Playlist{}, ErrBadLink
	}
	if err != nil {
		return Playlist{}, err
	}
	// Spotify and Apple Music links can also be albums or tracks; albums are
	// requested from Lidarr, and a track is not something albumarr requests.
	if t := str(raw["type"]); t != "" && t != "playlist" {
		return Playlist{}, ErrNotPlaylist
	}
	p := Playlist{
		Source: source,
		Name:   str(raw["name"]),
		Owner:  firstOf(str(raw["subtitle"]), ownerName(raw["owner"])),
		Image:  firstOf(str(raw["image_url"]), str(raw["image"])),
		URL:    firstOf(str(raw["url"]), link),
	}
	if source == Deezer {
		p.Key = firstOf(str(raw["id"]), id)
	} else {
		p.Key = str(raw["url_hash"])
	}
	if p.Key == "" || p.Name == "" {
		return Playlist{}, fmt.Errorf("%w: the playlist came back without a name or ID", ErrUnavailable)
	}
	if list, ok := raw["tracks"].([]any); ok {
		for _, t := range list {
			if m, ok := t.(map[string]any); ok {
				p.Tracks = append(p.Tracks, mirrorTrack(m))
			}
		}
	}
	return p, nil
}

// Add saves the playlist in SoulSync and starts its pipeline once (refresh, match,
// sync, download what is missing), and returns the mirror's ID. A pipeline that
// could not be started (another is running) is ErrBusy with the ID: the playlist
// is in SoulSync, it only waits for the next run.
func (c *Client) Add(ctx context.Context, p Playlist) (string, error) {
	if !c.Enabled() {
		return "", ErrNotConfigured
	}
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	tracks := p.Tracks
	if tracks == nil {
		tracks = []Track{}
	}
	// The link goes in description, as SoulSync's UI does for a pasted link.
	body := map[string]any{
		"source":             p.Source,
		"source_playlist_id": p.Key,
		"name":               p.Name,
		"tracks":             tracks,
		"description":        p.URL,
		"owner":              p.Owner,
		"image_url":          p.Image,
	}
	var saved struct {
		PlaylistID json.Number `json:"playlist_id"`
	}
	if err := c.call(ctx, http.MethodPost, "/api/mirror-playlist", body, &saved); err != nil {
		return "", err
	}
	id := saved.PlaylistID.String()
	if _, err := strconv.ParseInt(id, 10, 64); err != nil {
		return "", fmt.Errorf("%w: the mirror came back without an ID", ErrUnavailable)
	}
	if err := c.call(ctx, http.MethodPost, "/api/mirrored-playlists/"+id+"/pipeline/run", map[string]any{}, nil); err != nil {
		var rejected *RejectedError
		if errors.Is(err, ErrBusy) || errors.As(err, &rejected) {
			return id, ErrBusy
		}
		return id, err
	}
	return id, nil
}

// Status reads where a mirrored playlist's tracks are.
func (c *Client) Status(ctx context.Context, mirrorID string) (Status, error) {
	if !c.Enabled() {
		return Status{}, ErrNotConfigured
	}
	if _, err := strconv.ParseInt(mirrorID, 10, 64); err != nil {
		return Status{}, ErrBadLink
	}
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	var out struct {
		StatusCounts map[string]int `json:"status_counts"`
	}
	if err := c.call(ctx, http.MethodGet, "/api/mirrored-playlists/"+mirrorID, nil, &out); err != nil {
		return Status{}, err
	}
	return Status{Counts: out.StatusCounts}, nil
}

// call sends a request with the API key and decodes the answer. A 4xx carries
// SoulSync's own message as a RejectedError; anything else that fails is ErrUnavailable.
func (c *Client) call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %s", ErrUnavailable, redact(err))
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxBody))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	var msg struct {
		Error   string `json:"error"`
		Success *bool  `json:"success"`
	}
	_ = json.Unmarshal(data, &msg)
	switch {
	case res.StatusCode == http.StatusConflict:
		return ErrBusy
	case res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden:
		return fmt.Errorf("%w: SoulSync refused the API key (%d)", ErrUnavailable, res.StatusCode)
	case res.StatusCode >= 400 && res.StatusCode < 500 && msg.Error != "":
		return &RejectedError{Message: msg.Error}
	case res.StatusCode >= 300:
		return fmt.Errorf("%w: %s %s answered %d", ErrUnavailable, method, path, res.StatusCode)
	case msg.Success != nil && !*msg.Success:
		// The mirror route answers a refusal it considers the caller's with success:false.
		return &RejectedError{Message: firstOf(msg.Error, "SoulSync did not accept it")}
	}
	if out == nil {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("%w: unreadable answer from %s", ErrUnavailable, path)
	}
	return nil
}

// redact drops the address from a transport error: the log is no place for it.
func redact(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err.Error()
	}
	return err.Error()
}

// mirrorTrack is SoulSync's mirror normalizer (buildMirrorPayload in
// webui/src/routes/sync/-sync.import.ts), field for field: each source hands its
// tracks over in its own shape, and this is how SoulSync's UI flattens them.
func mirrorTrack(t map[string]any) Track {
	out := Track{
		TrackName:     firstOf(str(t["track_name"]), str(t["name"])),
		ArtistName:    str(t["artist_name"]),
		AlbumName:     str(t["album_name"]),
		DurationMS:    num(t["duration_ms"]),
		ImageURL:      str(t["image_url"]),
		SourceTrackID: firstOf(str(t["source_track_id"]), str(t["id"]), str(t["spotify_track_id"])),
	}
	if out.ArtistName == "" {
		switch a := t["artists"].(type) {
		case []any:
			if len(a) > 0 {
				if m, ok := a[0].(map[string]any); ok {
					out.ArtistName = str(m["name"])
				} else {
					out.ArtistName = str(a[0])
				}
			}
		case string:
			out.ArtistName = a
		}
	}
	album, _ := t["album"].(map[string]any)
	if out.AlbumName == "" {
		if album != nil {
			out.AlbumName = str(album["name"])
		} else {
			out.AlbumName = str(t["album"])
		}
	}
	if out.ImageURL == "" && album != nil {
		if imgs, ok := album["images"].([]any); ok && len(imgs) > 0 {
			if m, ok := imgs[0].(map[string]any); ok {
				out.ImageURL = str(m["url"])
			}
		}
	}
	if x, ok := t["extra_data"]; ok && x != nil {
		if b, err := json.Marshal(x); err == nil {
			out.ExtraData = b
		}
	}
	return out
}

func ownerName(v any) string {
	if m, ok := v.(map[string]any); ok {
		return str(m["name"])
	}
	return str(v)
}

// str is a JSON value as text: strings as they are, numbers in full.
func str(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case json.Number:
		return x.String()
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	return ""
}

func num(v any) int64 {
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n
		}
		if f, err := x.Float64(); err == nil {
			return int64(f)
		}
	case float64:
		return int64(x)
	}
	return 0
}

func firstOf(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
