package soulsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Miista/soulseerr/internal/issues"
)

// fake is a SoulSync that answers the routes soulseerr uses with what SoulSync
// answers, as read from its source (api/source_playlists.py, web_server.py,
// api/mirrored_playlists.py).
type fake struct {
	t        *testing.T
	mirrored map[string]any // the last /api/mirror-playlist body
	runs     int
	busy     bool

	wished     []map[string]any // each /api/v1/wishlist body
	wishedFor  []string         // and the X-Profile-Id it came with
	processed  int
	processFor string
	refuseWish bool // answer an add with 409, nothing written

	owned      map[string]bool // "name|artist" in the library
	checks     int
	checkFails bool // the library check's own failure: an empty answer, 200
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
	case r.Method == http.MethodPost && r.URL.Path == "/api/enhanced-search/library-check":
		// core/search/library_check.py: one bool per album, one dict per track, in
		// order; on its own failure the route answers both lists empty, with a 200.
		f.checks++
		if f.checkFails {
			_, _ = w.Write([]byte(`{"albums": [], "tracks": []}`))
			return
		}
		var ask struct {
			Albums []Named `json:"albums"`
			Tracks []Named `json:"tracks"`
		}
		_ = json.Unmarshal(body, &ask)
		albums := []bool{}
		for _, a := range ask.Albums {
			albums = append(albums, f.owned[a.Name+"|"+a.Artist])
		}
		tracks := []map[string]any{}
		for _, t := range ask.Tracks {
			tracks = append(tracks, map[string]any{"in_library": f.owned[t.Name+"|"+t.Artist], "in_wishlist": false})
		}
		b, _ := json.Marshal(map[string]any{"albums": albums, "tracks": tracks})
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
	case r.Method == http.MethodGet && r.URL.Path == "/api/profiles":
		// The web UI's list with sign-in on (api/user_profiles.py, #2162): a key is
		// not a signed-in admin, so it sees only profile 1. Kept for the key check.
		_, _ = w.Write([]byte(`{"success": true, "profiles": [
			{"id": 1, "name": "Alice", "is_admin": true, "disabled": false, "is_guest": false, "signin": "oidc"}
		]}`))
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/profiles":
		// The API's list (api/profiles.py): every profile, in the v1 envelope. The
		// guest and a turned-off profile are listed too.
		_, _ = w.Write([]byte(`{"success": true, "error": null, "data": {"profiles": [
			{"id": 1, "name": "Alice", "is_admin": true, "disabled": false, "is_guest": false, "signin": "oidc"},
			{"id": 2, "name": " bob ", "is_admin": false, "disabled": false, "is_guest": false, "signin": "oidc"},
			{"id": 3, "name": "Guest", "is_admin": false, "disabled": false, "is_guest": true, "signin": "picker"},
			{"id": 4, "name": "Old", "is_admin": false, "disabled": true, "is_guest": false, "signin": "password"}
		]}}`))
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

func TestAWrongKeyIsUnavailableNotRejected(t *testing.T) {
	c, _ := rig(t)
	c.key = "sk_wrong"
	var rejected *RejectedError
	if _, err := c.Profiles(context.Background()); !errors.Is(err, ErrUnavailable) || errors.As(err, &rejected) {
		t.Errorf("err = %v", err)
	}
}

func TestLibraryCheckAsksByNameAndAnswersInOrder(t *testing.T) {
	c, f := rig(t)
	f.owned = map[string]bool{"OK Computer|Radiohead": true, "Tinka|Burhan G": true}
	albums, tracks, err := c.LibraryCheck(context.Background(),
		[]Named{{Name: "Kid A", Artist: "Radiohead"}, {Name: "OK Computer", Artist: "Radiohead"}},
		[]Named{{Name: "Tinka", Artist: "Burhan G"}, {Name: "Airbag", Artist: "Radiohead"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(albums) != 2 || albums[0] || !albums[1] || len(tracks) != 2 || !tracks[0] || tracks[1] {
		t.Errorf("albums %v tracks %v", albums, tracks)
	}
	if a, tr, err := c.LibraryCheck(context.Background(), nil, nil); err != nil || len(a) != 0 || len(tr) != 0 || f.checks != 1 {
		t.Errorf("asking about nothing asks SoulSync nothing: %v %v %v, %d checks", a, tr, err, f.checks)
	}
}

func TestANicknamedCreditIsAskedAgainWithoutIt(t *testing.T) {
	c, f := rig(t)
	// The file says Anders Matthesen; MusicBrainz credits the nickname too.
	f.owned = map[string]bool{"Jul på Vesterbro|Anders Matthesen": true, "Lucky|Radiohead": true}
	_, tracks, err := c.LibraryCheck(context.Background(), nil, []Named{
		{Name: "Lucky", Artist: "Radiohead"},                           // found at once
		{Name: "Jul på Vesterbro", Artist: "Anders “Anden” Matthesen"}, // found the second time
		{Name: "Airbag", Artist: "Radiohead"},                          // missing, no nickname: not asked again
		{Name: "Nowhere", Artist: `Someone "Nick" Else`},               // missing either way
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []bool{true, true, false, false}; fmt.Sprint(tracks) != fmt.Sprint(want) {
		t.Errorf("tracks %v, want %v", tracks, want)
	}
	if f.checks != 2 {
		t.Errorf("%d checks, want 2", f.checks)
	}

	// Nothing nicknamed among the misses: one ask only.
	f.checks = 0
	if _, _, err := c.LibraryCheck(context.Background(), nil, []Named{{Name: "Airbag", Artist: "Radiohead"}}); err != nil || f.checks != 1 {
		t.Errorf("%d checks, %v", f.checks, err)
	}
}

func TestWithoutNickname(t *testing.T) {
	for in, want := range map[string]string{
		`Anders "Anden" Matthesen`:  "Anders Matthesen",
		"Anders “Anden” Matthesen":  "Anders Matthesen",
		"Anders ‘Anden’ Matthesen":  "Anders Matthesen",
		"Anders „Anden“ Matthesen":  "Anders Matthesen",
		`Dwayne "The Rock" Johnson`: "Dwayne Johnson",
		"Radiohead":                 "Radiohead",
		"Guns N' Roses":             "Guns N' Roses",
		`"Weird Al"`:                `"Weird Al"`,
	} {
		if got := WithoutNickname(in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
}

func TestAShortLibraryAnswerIsNoAnswer(t *testing.T) {
	// SoulSync's route answers {"albums": [], "tracks": []} when its own check
	// fails; that must not read as "none of it is in the library".
	c, f := rig(t)
	f.checkFails = true
	if _, _, err := c.LibraryCheck(context.Background(), []Named{{Name: "x", Artist: "y"}}, nil); !errors.Is(err, ErrUnavailable) {
		t.Errorf("err = %v", err)
	}
}

func TestAnAdminKeyPassesTheCheck(t *testing.T) {
	c, _ := rig(t)
	if err := c.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !c.Enabled() || len(c.Issues(context.Background())) != 0 {
		t.Error("an admin key is all soulseerr needs")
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
	// Everything is requested from SoulSync, so one not set up is an error that
	// says where to set it.
	if ids := issueIDs(New("", "").Issues(context.Background())); len(ids) != 1 || ids[0] != "soulsync-not-configured" {
		t.Errorf("not set up: %v", ids)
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
