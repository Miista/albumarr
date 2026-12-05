// Package soulsync hands playlists to SoulSync (github.com/Nezreka/SoulSync), which
// does everything after that: matching, downloading, tagging, filing and syncing.
// soulseerr only reads a pasted link, saves it in SoulSync as a mirrored playlist,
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
	"sync"
	"sync/atomic"
	"time"

	"github.com/Miista/soulseerr/internal/issues"
)

// Sources a link can come from: the names SoulSync's own link detection gives them
// (see web/static/vendor/soulsync-url-detect.js), which are also the mirror's source.
const (
	SpotifyPublic = "spotify_public"
	ITunesLink    = "itunes_link"
	Deezer        = "deezer"
	YouTube       = "youtube"
)

// ValidSource reports whether s is a source soulseerr can hand to SoulSync.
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
	// ErrReadOnlyKey means the API key is a read key. soulseerr writes (it saves
	// playlists, for other people's profiles), and only an admin key may.
	ErrReadOnlyKey = errors.New("soulsync: the API key is read-only, soulseerr needs an admin key")
	// ErrKeyRejected means SoulSync did not accept the key at all. It is also
	// ErrUnavailable: to whoever asked, SoulSync cannot be used.
	ErrKeyRejected = errors.New("soulsync: the API key was refused")
)

// insufficientScope is the code SoulSync answers a read key with, on any route it
// may not use (api/auth.py enforce_read_key_scope). It runs before every other
// gate, so it says what the key is whatever else is set.
const insufficientScope = "INSUFFICIENT_SCOPE"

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

// Reading a link can take long: a big Deezer playlist resolves every album for its
// track numbers. Everything else is quick.
const (
	readTimeout  = 3 * time.Minute
	writeTimeout = 30 * time.Second
	maxBody      = 16 << 20
)

// Client talks to one SoulSync. Its address and key can be replaced while it
// serves (the settings page applies a change at once), so they are read under a
// lock.
type Client struct {
	mu   sync.RWMutex
	base string
	key  string
	http *http.Client
	// readOnly is set when SoulSync said the key is a read key. It turns
	// requests off until a check finds an admin key, or another key is set.
	readOnly atomic.Bool
}

// New returns a client for SoulSync at base, with an API key from SoulSync's
// Settings → SoulSync API. Saving a playlist is a write, so it must not be a read
// key. With either missing the client is not configured and every call says so.
func New(base, key string) *Client {
	c := &Client{http: &http.Client{}}
	c.SetConfig(base, key)
	return c
}

// SetConfig points the client at another SoulSync, or another key. What was
// learned about the old key (that it was a read key) is forgotten.
func (c *Client) SetConfig(base, key string) {
	c.mu.Lock()
	c.base, c.key = strings.TrimRight(strings.TrimSpace(base), "/"), strings.TrimSpace(key)
	c.mu.Unlock()
	c.readOnly.Store(false)
}

func (c *Client) conf() (base, key string) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.base, c.key
}

// Enabled reports whether a SoulSync is configured with a key that may write:
// not known to be a read key.
func (c *Client) Enabled() bool { return c.configured() && !c.readOnly.Load() }

func (c *Client) configured() bool {
	if c == nil {
		return false
	}
	base, key := c.conf()
	return base != "" && key != ""
}

// Check asks SoulSync whether the key is an admin key, with a route only an admin
// key may use: nil for an admin key, ErrReadOnlyKey for a read key, and
// ErrUnavailable for a wrong key or a SoulSync that cannot be reached. A read key
// turns playlists off; an admin key turns them back on.
func (c *Client) Check(ctx context.Context) error {
	if !c.configured() {
		return ErrNotConfigured
	}
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	err := c.call(ctx, http.MethodGet, "/api/profiles", nil, nil)
	if err == nil {
		c.readOnly.Store(false)
	}
	return err
}

// Issues is what is wrong with SoulSync, for the Issues page. Everything is
// requested from SoulSync, so one that is not set up is an error too.
func (c *Client) Issues(ctx context.Context) []issues.Issue {
	if !c.configured() {
		return []issues.Issue{{
			ID: "soulsync-not-configured", Severity: issues.Error, Title: "SoulSync is not set up",
			Detail: "soulseerr sends every request to SoulSync and asks it what is in the library. Without it nothing can be requested.",
			Fix:    "Enter SoulSync's address and an admin API key under Settings → SoulSync.", Link: "#/settings",
		}}
	}
	switch err := c.Check(ctx); {
	case err == nil:
		return nil
	case errors.Is(err, ErrReadOnlyKey):
		return []issues.Issue{{
			ID: "soulsync-key-read-only", Severity: issues.Error, Title: "SoulSync's API key is read-only",
			Detail: "soulseerr puts requests on the asker's own wishlist and playlists in SoulSync, which only an admin key may do. Requests are off.",
			Fix:    "In SoulSync, create an API key with the admin scope (Settings → SoulSync API) and enter it under Settings → SoulSync.", Link: "#/settings",
		}}
	case errors.Is(err, ErrKeyRejected):
		return []issues.Issue{{
			ID: "soulsync-key-rejected", Severity: issues.Error, Title: "SoulSync rejected the API key",
			Detail: "soulseerr reached SoulSync, but it did not accept the key, so nothing can be requested.",
			Fix:    "Create an admin API key in SoulSync (Settings → SoulSync API) and enter it under Settings → SoulSync.", Link: "#/settings",
		}}
	default:
		return []issues.Issue{{
			ID: "soulsync-unreachable", Severity: issues.Error, Title: "SoulSync cannot be reached",
			Detail: "soulseerr could not get an answer from SoulSync. It may be down or restarting, or the address may be wrong. Nothing can be requested meanwhile.",
			Fix:    "Check that SoulSync is running and that the address under Settings → SoulSync is right, then check again.", Link: "#/settings",
		}}
	}
}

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
	// requested from Lidarr, and a track is not something soulseerr requests.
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

// Profile is a SoulSync profile someone's playlists can be made in.
type Profile struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// Profiles lists SoulSync's profiles that can hold a playlist: not the guest, not
// a turned-off one. SoulSync does not say which identity-provider account a
// profile is linked to, so the caller matches people to profiles another way.
//
// It reads the API's /api/v1/profiles, not the web UI's /api/profiles: with
// sign-in on, the web UI's list goes by the browser session, and a key is not a
// signed-in admin there, so it gets profile 1 alone (SoulSync #2162).
func (c *Client) Profiles(ctx context.Context) ([]Profile, error) {
	if !c.configured() {
		return nil, ErrNotConfigured
	}
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	var out struct {
		Data struct {
			Profiles []struct {
				ID       json.Number `json:"id"`
				Name     string      `json:"name"`
				Disabled bool        `json:"disabled"`
				IsGuest  bool        `json:"is_guest"`
			} `json:"profiles"`
		} `json:"data"`
	}
	if err := c.call(ctx, http.MethodGet, "/api/v1/profiles", nil, &out); err != nil {
		return nil, err
	}
	list := []Profile{}
	for _, p := range out.Data.Profiles {
		id, err := p.ID.Int64()
		if err != nil || id <= 0 || p.Disabled || p.IsGuest {
			continue
		}
		list = append(list, Profile{ID: id, Name: strings.TrimSpace(p.Name)})
	}
	return list, nil
}

// Add saves the playlist in SoulSync as profile's, starts its pipeline once
// (refresh, match, sync, download what is missing), and returns the mirror's ID.
// The pipeline then syncs it as that profile, to their media-server login. A
// pipeline that could not be started (another is running) is ErrBusy with the
// ID: the playlist is in SoulSync, it only waits for the next run.
func (c *Client) Add(ctx context.Context, p Playlist, profile int64) (string, error) {
	if !c.Enabled() {
		return "", ErrNotConfigured
	}
	if profile <= 0 {
		return "", fmt.Errorf("soulsync: a playlist needs a profile to belong to")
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
		// SoulSync makes the mirror for this profile when the key is an admin key;
		// left out it would be the key's own, profile 1 (Nezreka/SoulSync#2379).
		"profile_id": profile,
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

// Wish is some tracks of one album, to be put on a profile's wishlist. It
// carries the album as MusicBrainz knows it, so SoulSync files the tracks under
// the right album: a compilation under Various Artists, not under each track's
// artist, which is what happens when a track arrives without its album's credit.
type Wish struct {
	AlbumID        string      `json:"albumId"`             // MusicBrainz release-group ID
	ReleaseID      string      `json:"releaseId,omitempty"` // the release the track list came from, if known
	Album          string      `json:"album"`
	AlbumArtist    string      `json:"albumArtist"`
	Type           string      `json:"type,omitempty"`           // MusicBrainz primary type: Album, Single, EP, …
	SecondaryTypes []string    `json:"secondaryTypes,omitempty"` // Compilation, Soundtrack, …
	Date           string      `json:"date,omitempty"`           // release date, YYYY[-MM[-DD]]
	TrackTotal     int         `json:"trackTotal,omitempty"`
	Tracks         []WishTrack `json:"tracks"`
}

// WishTrack is one track of a Wish.
type WishTrack struct {
	Recording  string `json:"recording"` // MusicBrainz recording ID: the wishlist's track ID
	Title      string `json:"title"`
	Artist     string `json:"artist"`
	Disc       int    `json:"disc"`
	Number     int    `json:"number"`
	DurationMs int    `json:"durationMs,omitempty"`
}

// albumType is the release type in the words SoulSync's wishlist uses (Spotify's).
// A compilation is a secondary type in MusicBrainz, so it is looked for first.
func (w Wish) albumType() string {
	for _, s := range w.SecondaryTypes {
		if strings.EqualFold(s, "Compilation") {
			return "compilation"
		}
	}
	switch strings.ToLower(w.Type) {
	case "single":
		return "single"
	case "ep":
		return "ep"
	}
	return "album"
}

// trackData is one track in the shape SoulSync's wishlist stores (its
// spotify_data): what its own "add to wishlist" sends, keyed by the recording.
func (w Wish) trackData(t WishTrack) map[string]any {
	album := map[string]any{
		"name":         w.Album,
		"album_type":   w.albumType(),
		"artists":      []map[string]string{{"name": w.AlbumArtist}},
		"release_date": w.Date,
		"total_tracks": w.TrackTotal,
		"images":       []map[string]any{{"url": "https://coverartarchive.org/release-group/" + w.AlbumID + "/front-500"}},
	}
	if w.ReleaseID != "" {
		album["id"] = w.ReleaseID
	}
	artist := t.Artist
	if artist == "" {
		artist = w.AlbumArtist
	}
	d := map[string]any{
		"id":           t.Recording,
		"name":         t.Title,
		"artists":      []map[string]string{{"name": artist}},
		"album":        album,
		"track_number": t.Number,
		"disc_number":  t.Disc,
		"source":       "musicbrainz",
	}
	if t.DurationMs > 0 {
		d["duration_ms"] = t.DurationMs
	}
	return d
}

// AddWish puts the tracks on the profile's wishlist and starts a wishlist run
// at once, rather than waiting for SoulSync's own timer. A run that could not
// be started (one is going) is ErrBusy: the tracks are on the wishlist, the next
// run takes them. A track SoulSync turns down stops it there, with its words.
func (c *Client) AddWish(ctx context.Context, profile int64, w Wish) error {
	if !c.Enabled() {
		return ErrNotConfigured
	}
	if profile <= 0 {
		return fmt.Errorf("soulsync: a wish needs a profile to belong to")
	}
	if len(w.Tracks) == 0 {
		return ErrBadLink
	}
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	for _, t := range w.Tracks {
		body := map[string]any{
			"track_data":     w.trackData(t),
			"source_type":    "soulseerr",
			"failure_reason": "Requested in soulseerr",
		}
		// 409 here is not a busy pipeline but SoulSync writing nothing: the
		// profile may not request music, or hides explicit tracks (api/wishlist.py).
		err := c.callAs(ctx, http.MethodPost, "/api/v1/wishlist", profile, body, nil)
		if errors.Is(err, ErrBusy) {
			return &RejectedError{Message: fmt.Sprintf("SoulSync would not put %q on the wishlist for this person", t.Title)}
		}
		if err != nil {
			return err
		}
	}
	return c.callAs(ctx, http.MethodPost, "/api/v1/wishlist/process", profile, map[string]any{}, nil)
}

// Named is an album or a track by its name and its artist, as SoulSync's
// library check matches them.
type Named struct {
	Name   string `json:"name"`
	Artist string `json:"artist"`
}

// LibraryCheck asks SoulSync which albums and tracks are already in the
// library, by name and artist, the way its own search page badges results
// (POST /api/enhanced-search/library-check). The answers are in the order asked.
// It matches by name because the library mostly carries no MusicBrainz IDs.
//
// What is not found under an artist credit with a quoted nickname is asked once
// more without it: MusicBrainz credits Anders "Anden" Matthesen where the file
// says Anders Matthesen, and SoulSync folds case and accents but not that. If the
// second ask fails, the first answers stand.
func (c *Client) LibraryCheck(ctx context.Context, albums, tracks []Named) (albumsIn, tracksIn []bool, err error) {
	if !c.Enabled() {
		return nil, nil, ErrNotConfigured
	}
	if len(albums) == 0 && len(tracks) == 0 {
		return []bool{}, []bool{}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	albumsIn, tracksIn, err = c.libraryCheck(ctx, albums, tracks)
	if err != nil {
		return nil, nil, err
	}
	againAlbums, albumAt := retryWithoutNickname(albums, albumsIn)
	againTracks, trackAt := retryWithoutNickname(tracks, tracksIn)
	if len(againAlbums) == 0 && len(againTracks) == 0 {
		return albumsIn, tracksIn, nil
	}
	a2, t2, err := c.libraryCheck(ctx, againAlbums, againTracks)
	if err != nil {
		return albumsIn, tracksIn, nil
	}
	for i, in := range a2 {
		albumsIn[albumAt[i]] = albumsIn[albumAt[i]] || in
	}
	for i, in := range t2 {
		tracksIn[trackAt[i]] = tracksIn[trackAt[i]] || in
	}
	return albumsIn, tracksIn, nil
}

// retryWithoutNickname is what was not found and whose artist credit reads
// differently without its quoted nickname, with where each came from.
func retryWithoutNickname(asked []Named, found []bool) (again []Named, at []int) {
	for i, n := range asked {
		if found[i] {
			continue
		}
		if plain := WithoutNickname(n.Artist); plain != n.Artist && plain != "" {
			again = append(again, Named{Name: n.Name, Artist: plain})
			at = append(at, i)
		}
	}
	return again, at
}

// nickname is a quoted word or words inside a name, in straight or typographic
// quotes: the "Anden" in Anders "Anden" Matthesen.
var nickname = regexp.MustCompile(`\s*(?:"[^"]+"|“[^”]+”|„[^“”]+[“”]|'[^']+'|‘[^’]+’)\s*`)

// WithoutNickname drops quoted nicknames from an artist credit and tidies the
// spaces: Anders "Anden" Matthesen is Anders Matthesen. A name that is all quote
// is left as it is.
func WithoutNickname(artist string) string {
	plain := strings.Join(strings.Fields(nickname.ReplaceAllString(artist, " ")), " ")
	if plain == "" {
		return artist
	}
	return plain
}

// libraryCheck is one ask of the library check.
func (c *Client) libraryCheck(ctx context.Context, albums, tracks []Named) (albumsIn, tracksIn []bool, err error) {
	if albums == nil {
		albums = []Named{}
	}
	if tracks == nil {
		tracks = []Named{}
	}
	var out struct {
		Albums []bool `json:"albums"`
		Tracks []struct {
			InLibrary bool `json:"in_library"`
		} `json:"tracks"`
	}
	if err := c.call(ctx, http.MethodPost, "/api/enhanced-search/library-check", map[string]any{"albums": albums, "tracks": tracks}, &out); err != nil {
		return nil, nil, err
	}
	// The route answers an empty result when its own check fails, rather than an
	// error: a short answer is no answer, not "nothing is in the library".
	if len(out.Albums) != len(albums) || len(out.Tracks) != len(tracks) {
		return nil, nil, fmt.Errorf("%w: the library check answered for %d of %d albums and %d of %d tracks",
			ErrUnavailable, len(out.Albums), len(albums), len(out.Tracks), len(tracks))
	}
	tracksIn = make([]bool, len(out.Tracks))
	for i, t := range out.Tracks {
		tracksIn[i] = t.InLibrary
	}
	return out.Albums, tracksIn, nil
}

// call sends a request with the API key and decodes the answer. A 4xx carries
// SoulSync's own message as a RejectedError; anything else that fails is ErrUnavailable.
func (c *Client) call(ctx context.Context, method, path string, in, out any) error {
	return c.callAs(ctx, method, path, 0, in, out)
}

// callAs is call on behalf of a profile (X-Profile-Id), which /api/v1 honours
// for an admin key. 0 is the key's own.
func (c *Client) callAs(ctx context.Context, method, path string, profile int64, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	base, key := c.conf()
	req, err := http.NewRequestWithContext(ctx, method, base+path, body)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	if profile > 0 {
		req.Header.Set("X-Profile-Id", strconv.FormatInt(profile, 10))
	}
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
	msg := readError(data)
	switch {
	case res.StatusCode == http.StatusConflict:
		return ErrBusy
	case res.StatusCode == http.StatusForbidden && msg.Code == insufficientScope:
		c.readOnly.Store(true)
		return ErrReadOnlyKey
	case res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden:
		return fmt.Errorf("%w: %w (%d)", ErrUnavailable, ErrKeyRejected, res.StatusCode)
	case res.StatusCode >= 400 && res.StatusCode < 500 && msg.Message != "":
		return &RejectedError{Message: msg.Message}
	case res.StatusCode >= 300:
		return fmt.Errorf("%w: %s %s answered %d", ErrUnavailable, method, path, res.StatusCode)
	case msg.Failed:
		// The mirror route answers a refusal it considers the caller's with success:false.
		return &RejectedError{Message: firstOf(msg.Message, "SoulSync did not accept it")}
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

// answerError is what an answer says went wrong.
type answerError struct {
	Code    string // the /api/v1 envelope's code, e.g. INSUFFICIENT_SCOPE
	Message string
	Failed  bool // success: false
}

// readError reads both shapes SoulSync answers errors in: the web UI routes'
// {"error": "text"} and the API envelope's {"error": {"code", "message"}}.
func readError(data []byte) answerError {
	var raw struct {
		Error   json.RawMessage `json:"error"`
		Success *bool           `json:"success"`
	}
	if json.Unmarshal(data, &raw) != nil {
		return answerError{}
	}
	out := answerError{Failed: raw.Success != nil && !*raw.Success}
	var text string
	var env struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	switch {
	case json.Unmarshal(raw.Error, &text) == nil:
		out.Message = text
	case json.Unmarshal(raw.Error, &env) == nil:
		out.Code, out.Message = env.Code, env.Message
	}
	return out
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
