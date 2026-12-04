package soulsync

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Miista/albumarr/internal/issues"
)

// fake is a SoulSync that answers the routes albumarr uses with what SoulSync
// answers, as read from its source (api/source_playlists.py, web_server.py,
// api/mirrored_playlists.py).
type fake struct {
	t        *testing.T
	mirrored map[string]any // the last /api/mirror-playlist body
	runs     int
	busy     bool
	counts   map[string]int

	wished     []map[string]any // each /api/v1/wishlist body
	wishedFor  []string         // and the X-Profile-Id it came with
	processed  int
	processFor string
	refuseWish bool                // answer an add with 409, nothing written
	wishlist   map[string][]string // profile -> spotify_track_id of each row
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Header.Get("Authorization") {
	case "Bearer sk_test": // an admin key
	case "Bearer sk_read":
		// A read key, refused before anything else outside GET /api/v1/ (api/auth.py
		// enforce_read_key_scope, api_error's envelope).
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"success": false, "data": null, "error": {"code": "INSUFFICIENT_SCOPE",
			"message": "This API key is read-only. It can fetch library and status data but cannot change anything or read settings, keys or profiles."}, "pagination": null}`))
		return
	case "Bearer sk_revoked":
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"success": false, "data": null, "error": {"code": "INVALID_KEY", "message": "Invalid API key."}, "pagination": null}`))
		return
	default:
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	body, _ := io.ReadAll(r.Body)
	in := map[string]any{}
	_ = json.Unmarshal(body, &in)
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/spotify/parse-public":
		if !strings.Contains(in["url"].(string), "open.spotify.com/playlist/") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error": "Invalid Spotify URL. Please use a playlist or album link from open.spotify.com"}`))
			return
		}
		_, _ = w.Write([]byte(`{"id": "37i9dQZF1DXcBWIGoYBM5M", "type": "playlist", "name": "Today's Top Hits", "subtitle": "Spotify",
			"url": "https://open.spotify.com/playlist/37i9dQZF1DXcBWIGoYBM5M", "url_hash": "a1b2c3d4e5f6", "track_count": 2,
			"tracks": [
				{"id": "t1", "name": "Espresso", "artists": [{"name": "Sabrina Carpenter"}], "album": {"name": "", "images": []}, "duration_ms": 175000},
				{"id": "t2", "name": "Birds", "artists": ["Billie Eilish", "Someone"], "album": {"name": "Hit Me Hard", "images": [{"url": "https://i.example/c.jpg"}]}, "duration_ms": 210000.0}
			]}`))
	case r.Method == http.MethodPost && r.URL.Path == "/api/itunes-link/parse":
		_, _ = w.Write([]byte(`{"id": "1440", "type": "album", "name": "Some Album", "url_hash": "ffff", "tracks": []}`))
	case r.Method == http.MethodGet && r.URL.Path == "/api/deezer/playlist/908622995":
		_, _ = w.Write([]byte(`{"id": 908622995, "name": "Deezer Hits", "owner": {"name": "Deezer"}, "image_url": "https://i.example/d.jpg",
			"tracks": [{"id": 1, "name": "Song", "artist_name": "Artist", "album_name": "Album", "duration_ms": 1000}]}`))
	case r.Method == http.MethodPost && r.URL.Path == "/api/mirror-playlist":
		f.mirrored = in
		_, _ = w.Write([]byte(`{"success": true, "playlist_id": 42}`))
	case r.Method == http.MethodPost && r.URL.Path == "/api/mirrored-playlists/42/pipeline/run":
		f.runs++
		if f.busy {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error": "A playlist pipeline is already running"}`))
			return
		}
		_, _ = w.Write([]byte(`{"success": true, "state": {"status": "running"}}`))
	case r.Method == http.MethodGet && r.URL.Path == "/api/mirrored-playlists/42":
		b, _ := json.Marshal(map[string]any{"id": 42, "status_counts": f.counts})
		_, _ = w.Write(b)
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/wishlist":
		// api/wishlist.py: 201 created, 409 nothing written.
		if f.refuseWish {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"success": false, "data": null, "error": {"code": "WISHLIST_CONFLICT", "message": "Track was not added to wishlist."}}`))
			return
		}
		f.wished = append(f.wished, in)
		f.wishedFor = append(f.wishedFor, r.Header.Get("X-Profile-Id"))
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"success": true, "data": {"created": true}, "error": null}`))
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/wishlist/process":
		f.processed++
		f.processFor = r.Header.Get("X-Profile-Id")
		if f.busy {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"success": false, "data": null, "error": {"code": "ALREADY_RUNNING", "message": "Wishlist processing is already running."}}`))
			return
		}
		_, _ = w.Write([]byte(`{"success": true, "data": {"started": true}, "error": null}`))
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/wishlist":
		// Two rows a page, to make the client page through.
		rows := f.wishlist[r.Header.Get("X-Profile-Id")]
		page := 1
		if p := r.URL.Query().Get("page"); p != "" {
			page = int(p[0] - '0')
		}
		pages := (len(rows) + 1) / 2
		var out []map[string]any
		for i := (page - 1) * 2; i < len(rows) && i < page*2; i++ {
			out = append(out, map[string]any{"id": i + 1, "track_id": rows[i], "spotify_track_id": rows[i], "track_name": "x"})
		}
		b, _ := json.Marshal(map[string]any{"success": true, "data": map[string]any{"tracks": out},
			"pagination": map[string]any{"page": page, "total_pages": max(pages, 1)}})
		_, _ = w.Write(b)
	case r.Method == http.MethodGet && r.URL.Path == "/api/profiles":
		// An admin's view (core/permissions.py profile_view_for): every field but
		// no linked identity. The guest and a turned-off profile are listed too.
		_, _ = w.Write([]byte(`{"success": true, "profiles": [
			{"id": 1, "name": "Alice", "is_admin": true, "disabled": false, "is_guest": false, "signin": "oidc"},
			{"id": 2, "name": " bob ", "is_admin": false, "disabled": false, "is_guest": false, "signin": "oidc"},
			{"id": 3, "name": "Guest", "is_admin": false, "disabled": false, "is_guest": true, "signin": "picker"},
			{"id": 4, "name": "Old", "is_admin": false, "disabled": true, "is_guest": false, "signin": "password"}
		]}`))
	default:
		f.t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func rig(t *testing.T) (*Client, *fake) {
	f := &fake{t: t}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return New(srv.URL+"/", "sk_test"), f
}

func TestResolveFlattensTracksLikeSoulSyncsUI(t *testing.T) {
	c, _ := rig(t)
	p, err := c.Resolve(context.Background(), SpotifyPublic, "https://open.spotify.com/playlist/37i9dQZF1DXcBWIGoYBM5M?si=x", "37i9dQZF1DXcBWIGoYBM5M")
	if err != nil {
		t.Fatal(err)
	}
	if p.Key != "a1b2c3d4e5f6" || p.Name != "Today's Top Hits" || p.Owner != "Spotify" || len(p.Tracks) != 2 {
		t.Fatalf("got %+v", p)
	}
	want := []Track{
		{TrackName: "Espresso", ArtistName: "Sabrina Carpenter", DurationMS: 175000, SourceTrackID: "t1"},
		{TrackName: "Birds", ArtistName: "Billie Eilish", AlbumName: "Hit Me Hard", DurationMS: 210000, ImageURL: "https://i.example/c.jpg", SourceTrackID: "t2"},
	}
	for i, w := range want {
		if g := p.Tracks[i]; g.TrackName != w.TrackName || g.ArtistName != w.ArtistName || g.AlbumName != w.AlbumName ||
			g.DurationMS != w.DurationMS || g.ImageURL != w.ImageURL || g.SourceTrackID != w.SourceTrackID {
			t.Errorf("track %d = %+v, want %+v", i, g, w)
		}
	}
}

func TestResolveDeezerKeysOnItsID(t *testing.T) {
	c, _ := rig(t)
	p, err := c.Resolve(context.Background(), Deezer, "https://www.deezer.com/en/playlist/908622995", "908622995")
	if err != nil {
		t.Fatal(err)
	}
	if p.Key != "908622995" || p.Owner != "Deezer" || p.Image != "https://i.example/d.jpg" || p.Tracks[0].ArtistName != "Artist" || p.Tracks[0].SourceTrackID != "1" {
		t.Errorf("got %+v", p)
	}
	if _, err := c.Resolve(context.Background(), Deezer, "x", "../../api/x"); !errors.Is(err, ErrBadLink) {
		t.Errorf("a Deezer ID must be digits: %v", err)
	}
}

func TestResolvePassesSoulSyncsWordsOn(t *testing.T) {
	c, _ := rig(t)
	_, err := c.Resolve(context.Background(), SpotifyPublic, "https://open.spotify.com/track/abc", "")
	var rejected *RejectedError
	if !errors.As(err, &rejected) || !strings.Contains(rejected.Message, "Invalid Spotify URL") {
		t.Errorf("err = %v", err)
	}
}

func TestResolveRefusesAlbums(t *testing.T) {
	c, _ := rig(t)
	if _, err := c.Resolve(context.Background(), ITunesLink, "https://music.apple.com/us/album/x/1440", ""); !errors.Is(err, ErrNotPlaylist) {
		t.Errorf("err = %v", err)
	}
}

func TestAddMirrorsLikeSoulSyncsUIAndStartsThePipeline(t *testing.T) {
	c, f := rig(t)
	p, _ := c.Resolve(context.Background(), SpotifyPublic, "https://open.spotify.com/playlist/37i9dQZF1DXcBWIGoYBM5M", "")
	id, err := c.Add(context.Background(), p, 2)
	if err != nil || id != "42" {
		t.Fatalf("id %q, err %v", id, err)
	}
	m := f.mirrored
	if m["profile_id"] != float64(2) {
		t.Errorf("the mirror must be made for profile 2, body said %v", m["profile_id"])
	}
	if m["source"] != "spotify_public" || m["source_playlist_id"] != "a1b2c3d4e5f6" || m["name"] != "Today's Top Hits" ||
		m["owner"] != "Spotify" || m["description"] != "https://open.spotify.com/playlist/37i9dQZF1DXcBWIGoYBM5M" {
		t.Errorf("mirror body = %v", m)
	}
	if tracks := m["tracks"].([]any); len(tracks) != 2 || tracks[0].(map[string]any)["track_name"] != "Espresso" {
		t.Errorf("tracks = %v", m["tracks"])
	}
	if f.runs != 1 {
		t.Errorf("pipeline started %d times", f.runs)
	}
}

func TestAddWhileAPipelineRunsIsBusyButSaved(t *testing.T) {
	c, f := rig(t)
	f.busy = true
	id, err := c.Add(context.Background(), Playlist{Source: SpotifyPublic, Key: "k", Name: "n"}, 1)
	if !errors.Is(err, ErrBusy) || id != "42" {
		t.Errorf("id %q, err %v", id, err)
	}
}

func TestAddNeedsAProfile(t *testing.T) {
	c, f := rig(t)
	if _, err := c.Add(context.Background(), Playlist{Source: SpotifyPublic, Key: "k", Name: "n"}, 0); err == nil {
		t.Error("a playlist without a profile would land on the key's own profile")
	}
	if f.mirrored != nil {
		t.Error("nothing should reach SoulSync")
	}
}

func TestProfilesLeavesOutTheGuestAndTurnedOffOnes(t *testing.T) {
	c, _ := rig(t)
	got, err := c.Profiles(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []Profile{{ID: 1, Name: "Alice"}, {ID: 2, Name: "bob"}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestStatusIsCompleteWhenNothingIsOnItsWay(t *testing.T) {
	c, f := rig(t)
	for _, tc := range []struct {
		counts map[string]int
		want   bool
	}{
		{map[string]int{"unchecked": 2}, false},
		{map[string]int{"in_library": 3, "wishlisted": 1}, false},
		{map[string]int{"in_library": 3, "missing": 1}, false},
		{map[string]int{"in_library": 38, "needs_match": 2}, true},
		{map[string]int{"in_library": 4}, true},
		{map[string]int{}, false},
	} {
		f.counts = tc.counts
		st, err := c.Status(context.Background(), "42")
		if err != nil {
			t.Fatal(err)
		}
		if st.Complete() != tc.want {
			t.Errorf("%v: complete = %v", tc.counts, st.Complete())
		}
	}
}

func TestAWrongKeyIsUnavailableNotRejected(t *testing.T) {
	c, _ := rig(t)
	c.key = "sk_wrong"
	if _, err := c.Status(context.Background(), "42"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("err = %v", err)
	}
}

func TestAnAdminKeyPassesTheCheck(t *testing.T) {
	c, _ := rig(t)
	if err := c.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !c.Enabled() || len(c.Issues(context.Background())) != 0 {
		t.Error("an admin key is all albumarr needs")
	}
}

func TestAReadKeyTurnsPlaylistsOff(t *testing.T) {
	c, _ := rig(t)
	c.key = "sk_read"
	if err := c.Check(context.Background()); !errors.Is(err, ErrReadOnlyKey) {
		t.Fatalf("err = %v", err)
	}
	if c.Enabled() {
		t.Error("playlists must be off with a read key")
	}
	if ids := issueIDs(c.Issues(context.Background())); len(ids) != 1 || ids[0] != "soulsync-key-read-only" {
		t.Errorf("issues = %v", ids)
	}
	// Found out on an approval instead of a check, it is the same.
	c2, _ := rig(t)
	c2.key = "sk_read"
	if _, err := c2.Add(context.Background(), Playlist{Source: SpotifyPublic, Key: "k", Name: "n"}, 1); !errors.Is(err, ErrReadOnlyKey) || c2.Enabled() {
		t.Errorf("add: err = %v, enabled = %v", err, c2.Enabled())
	}
	// An admin key found later turns them back on.
	c.key = "sk_test"
	if err := c.Check(context.Background()); err != nil || !c.Enabled() {
		t.Errorf("after an admin key: err = %v, enabled = %v", err, c.Enabled())
	}
}

func TestARefusedKeyIsAnIssueButNotReadOnly(t *testing.T) {
	for _, key := range []string{"sk_revoked", "sk_wrong"} {
		c, _ := rig(t)
		c.key = key
		err := c.Check(context.Background())
		if !errors.Is(err, ErrKeyRejected) || !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrReadOnlyKey) {
			t.Errorf("%s: err = %v", key, err)
		}
		if ids := issueIDs(c.Issues(context.Background())); len(ids) != 1 || ids[0] != "soulsync-key-rejected" {
			t.Errorf("%s: issues = %v", key, ids)
		}
	}
}

func TestAnUnreachableSoulSyncIsAnIssue(t *testing.T) {
	c := New("http://127.0.0.1:1", "sk_test")
	if ids := issueIDs(c.Issues(context.Background())); len(ids) != 1 || ids[0] != "soulsync-unreachable" {
		t.Errorf("issues = %v", ids)
	}
	if !c.Enabled() {
		t.Error("a SoulSync that is down says nothing about the key")
	}
	if New("", "").Issues(context.Background()) != nil {
		t.Error("no SoulSync configured is not an issue")
	}
}

func julemusik() Wish {
	return Wish{
		AlbumID: "11111111-2222-4333-8444-555555555555", ReleaseID: "66666666-7777-4888-8999-000000000000",
		Album: "Julemusik 2025", AlbumArtist: "Various Artists", Type: "Album", SecondaryTypes: []string{"Compilation"},
		Date: "2025-10-03", TrackTotal: 50,
		Tracks: []WishTrack{
			{Recording: "aaaaaaaa-0000-4000-8000-000000000019", Title: "Guld Jul", Artist: "Gulddreng", Disc: 1, Number: 19, DurationMs: 232000},
			{Recording: "aaaaaaaa-0000-4000-8000-000000000001", Title: "Tinka", Disc: 1, Number: 1},
		},
	}
}

func TestAddWishPutsEachTrackOnTheProfilesWishlistAsACompilationTrack(t *testing.T) {
	c, f := rig(t)
	if err := c.AddWish(context.Background(), 2, julemusik()); err != nil {
		t.Fatal(err)
	}
	if len(f.wished) != 2 || f.wishedFor[0] != "2" || f.wishedFor[1] != "2" {
		t.Fatalf("wished %d for %v", len(f.wished), f.wishedFor)
	}
	td := f.wished[0]["track_data"].(map[string]any)
	album := td["album"].(map[string]any)
	// What the Julemusik tracks lacked: the album's own credit and its type.
	if album["album_type"] != "compilation" || album["artists"].([]any)[0].(map[string]any)["name"] != "Various Artists" ||
		album["name"] != "Julemusik 2025" || album["release_date"] != "2025-10-03" || album["total_tracks"] != float64(50) ||
		album["id"] != "66666666-7777-4888-8999-000000000000" {
		t.Errorf("album = %v", album)
	}
	if td["id"] != "aaaaaaaa-0000-4000-8000-000000000019" || td["name"] != "Guld Jul" || td["track_number"] != float64(19) ||
		td["artists"].([]any)[0].(map[string]any)["name"] != "Gulddreng" || td["duration_ms"] != float64(232000) {
		t.Errorf("track = %v", td)
	}
	// A track without its own artist is the album's.
	if a := f.wished[1]["track_data"].(map[string]any)["artists"].([]any)[0].(map[string]any)["name"]; a != "Various Artists" {
		t.Errorf("second track's artist = %v", a)
	}
	if f.processed != 1 || f.processFor != "2" {
		t.Errorf("a wishlist run should start at once for profile 2: %d, %q", f.processed, f.processFor)
	}
}

func TestAddWishAlbumTypes(t *testing.T) {
	for _, tc := range []struct {
		typ  string
		sec  []string
		want string
	}{
		{"Album", nil, "album"},
		{"Single", nil, "single"},
		{"EP", nil, "ep"},
		{"Album", []string{"Soundtrack"}, "album"},
		{"Album", []string{"Live", "Compilation"}, "compilation"},
		{"Broadcast", nil, "album"},
	} {
		if got := (Wish{Type: tc.typ, SecondaryTypes: tc.sec}).albumType(); got != tc.want {
			t.Errorf("%s %v: %q, want %q", tc.typ, tc.sec, got, tc.want)
		}
	}
}

func TestAddWishWhileARunGoesIsBusyButAdded(t *testing.T) {
	c, f := rig(t)
	f.busy = true
	if err := c.AddWish(context.Background(), 1, julemusik()); !errors.Is(err, ErrBusy) {
		t.Fatalf("err = %v", err)
	}
	if len(f.wished) != 2 {
		t.Errorf("the tracks should be on the wishlist anyway, %d are", len(f.wished))
	}
}

func TestAWishSoulSyncWritesNothingForIsRefusedNotBusy(t *testing.T) {
	c, f := rig(t)
	f.refuseWish = true
	err := c.AddWish(context.Background(), 2, julemusik())
	var rejected *RejectedError
	if !errors.As(err, &rejected) || errors.Is(err, ErrBusy) || !strings.Contains(rejected.Message, "Guld Jul") {
		t.Fatalf("err = %v", err)
	}
	if f.processed != 0 {
		t.Error("no run for nothing added")
	}
}

func TestAddWishNeedsAProfileAndTracks(t *testing.T) {
	c, f := rig(t)
	if err := c.AddWish(context.Background(), 0, julemusik()); err == nil {
		t.Error("no profile")
	}
	if err := c.AddWish(context.Background(), 1, Wish{}); err == nil {
		t.Error("no tracks")
	}
	if len(f.wished) != 0 {
		t.Error("nothing should reach SoulSync")
	}
}

func TestWishingFindsTheTracksStillWaitingOnEveryPage(t *testing.T) {
	c, f := rig(t)
	f.wishlist = map[string][]string{
		"2": {"other-1", "other-2", "other-3", "aaaaaaaa-0000-4000-8000-000000000019::Julemusik 2025", "other-4"},
		"1": {"aaaaaaaa-0000-4000-8000-000000000001"},
	}
	got, err := c.Wishing(context.Background(), 2, []string{"aaaaaaaa-0000-4000-8000-000000000019", "aaaaaaaa-0000-4000-8000-000000000001"})
	if err != nil {
		t.Fatal(err)
	}
	// Guld Jul is on page 2, under a second album's key; Tinka is on profile 1's list, not 2's.
	if len(got) != 1 || !got["aaaaaaaa-0000-4000-8000-000000000019"] {
		t.Errorf("waiting = %v", got)
	}
}

func issueIDs(list []issues.Issue) []string {
	ids := []string{}
	for _, i := range list {
		ids = append(ids, i.ID)
	}
	return ids
}

func TestNotConfigured(t *testing.T) {
	c := New("", "")
	if c.Enabled() {
		t.Fatal("enabled without a URL")
	}
	if _, err := c.Resolve(context.Background(), SpotifyPublic, "x", ""); !errors.Is(err, ErrNotConfigured) {
		t.Errorf("err = %v", err)
	}
}
