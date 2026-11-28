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
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer sk_test" {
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
	id, err := c.Add(context.Background(), p)
	if err != nil || id != "42" {
		t.Fatalf("id %q, err %v", id, err)
	}
	m := f.mirrored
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
	id, err := c.Add(context.Background(), Playlist{Source: SpotifyPublic, Key: "k", Name: "n"})
	if !errors.Is(err, ErrBusy) || id != "42" {
		t.Errorf("id %q, err %v", id, err)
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

func TestNotConfigured(t *testing.T) {
	c := New("", "")
	if c.Enabled() {
		t.Fatal("enabled without a URL")
	}
	if _, err := c.Resolve(context.Background(), SpotifyPublic, "x", ""); !errors.Is(err, ErrNotConfigured) {
		t.Errorf("err = %v", err)
	}
}
