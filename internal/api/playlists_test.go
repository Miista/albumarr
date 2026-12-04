package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/Miista/albumarr/internal/auth"
	"github.com/Miista/albumarr/internal/requests"
	"github.com/Miista/albumarr/internal/soulsync"
	"github.com/Miista/albumarr/internal/users"
)

// fakePlaylists is SoulSync having read a playlist link as the given playlist.
type fakePlaylists struct {
	pl        soulsync.Playlist
	profiles  []soulsync.Profile
	tracksFor string
	picked    []string
	tracksErr error
}

func (f *fakePlaylists) SoulSyncProfiles(context.Context) ([]soulsync.Profile, error) {
	return f.profiles, nil
}

func (f *fakePlaylists) TracksEnabled() bool { return true }

func (f *fakePlaylists) SubmitTracks(_ context.Context, _ auth.Principal, id string, recordings []string) (requests.Outcome, error) {
	f.tracksFor, f.picked = id, recordings
	if f.tracksErr != nil {
		return requests.Outcome{}, f.tracksErr
	}
	return requests.Outcome{Result: string(requests.ResultPending), Record: requests.Record{Kind: requests.KindTracks, Tracks: len(recordings)}}, nil
}

func (f *fakePlaylists) PlaylistsEnabled() bool { return true }

func (f *fakePlaylists) ResolvePlaylist(context.Context, auth.Principal, string, string, string) (soulsync.Playlist, error) {
	return f.pl, nil
}

func (f *fakePlaylists) PendingPlaylist(soulsync.Playlist) (requests.Record, bool, error) {
	return requests.Record{}, false, nil
}

func (f *fakePlaylists) SubmitPlaylist(context.Context, auth.Principal, string, string, string) (requests.Outcome, error) {
	return requests.Outcome{}, nil
}

func TestRequestingTracksPassesOnlyTheIDs(t *testing.T) {
	pl := &fakePlaylists{}
	mux := http.NewServeMux()
	New(&fakeCatalog{}, &fakeCovers{}, &fakeSettings{}, adminAuth(), &fakeUsers{}, &fakeRequests{}, &fakeIssues{}, zerolog.Nop()).
		Playlists(pl).Routes(mux)
	const id = "b1392450-e666-3926-a536-22c65f834433"

	rec := postBody(mux, "/api/album/"+id+"/tracks/request", `{"recordings":["r1","r2"]}`, guard)
	if rec.Code != http.StatusAccepted || pl.tracksFor != id || len(pl.picked) != 2 || pl.picked[1] != "r2" {
		t.Fatalf("%d %s, for %q picked %v", rec.Code, rec.Body, pl.tracksFor, pl.picked)
	}
	if !strings.Contains(rec.Body.String(), `"result":"pending"`) {
		t.Errorf("body = %s", rec.Body)
	}

	pl.tracksErr = requests.ErrBadTracks
	if rec := postBody(mux, "/api/album/"+id+"/tracks/request", `{"recordings":["x"]}`, guard); rec.Code != http.StatusBadRequest {
		t.Errorf("bad tracks: %d", rec.Code)
	}
	if rec := postBody(mux, "/api/album/"+id+"/tracks/request", `{"recordings":["x"],"title":"forged"}`, guard); rec.Code != http.StatusBadRequest {
		t.Errorf("an unknown field must be refused: %d", rec.Code)
	}
	if rec := postBody(mux, "/api/album/"+id+"/tracks/request", `{"recordings":["x"]}`, nil); rec.Code != http.StatusForbidden {
		t.Errorf("without the write guard: %d", rec.Code)
	}
}

func TestLinkingAPersonToASoulSyncProfile(t *testing.T) {
	two := int64(2)
	u := &fakeUsers{list: []users.User{
		{Sub: "sub-s", Name: "Søren"},
		{Sub: "sub-c", Name: "cindy"},
		{Sub: "sub-k", Name: "Kim", SoulSyncProfile: &two},
	}}
	pl := &fakePlaylists{profiles: []soulsync.Profile{{ID: 1, Name: "søren"}, {ID: 2, Name: "Cindy"}}}
	mux := http.NewServeMux()
	New(&fakeCatalog{}, &fakeCovers{}, &fakeSettings{}, adminAuth(), u, &fakeRequests{}, &fakeIssues{}, zerolog.Nop()).
		Playlists(pl).Routes(mux)

	// The list says which profile each unlinked person's name would pick; Kim is
	// linked already, so no guess is offered for him.
	rec := get(mux, "/api/soulsync/profiles")
	if rec.Code != http.StatusOK {
		t.Fatalf("profiles: %d %s", rec.Code, rec.Body)
	}
	var out struct {
		Enabled  bool               `json:"enabled"`
		Profiles []soulsync.Profile `json:"profiles"`
		Matches  map[string]int64   `json:"matches"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !out.Enabled || len(out.Profiles) != 2 || out.Matches["sub-s"] != 1 || out.Matches["sub-c"] != 2 || len(out.Matches) != 2 {
		t.Errorf("got %+v", out)
	}

	// Linking answers with the users list as stored, and null unlinks.
	rec = postBody(mux, "/api/users/soulsync-profile", `{"sub":"sub-s","profile":1}`, guard)
	if rec.Code != http.StatusOK || u.list[0].SoulSyncProfile == nil || *u.list[0].SoulSyncProfile != 1 {
		t.Fatalf("link: %d %s", rec.Code, rec.Body)
	}
	rec = postBody(mux, "/api/users/soulsync-profile", `{"sub":"sub-s","profile":null}`, guard)
	if rec.Code != http.StatusOK || u.list[0].SoulSyncProfile != nil {
		t.Fatalf("unlink: %d %s", rec.Code, rec.Body)
	}
	for name, body := range map[string]string{
		"no sub":       `{"profile":1}`,
		"zero":         `{"sub":"sub-s","profile":0}`,
		"negative":     `{"sub":"sub-s","profile":-3}`,
		"not a number": `{"sub":"sub-s","profile":"1"}`,
	} {
		if rec := postBody(mux, "/api/users/soulsync-profile", body, guard); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", name, rec.Code)
		}
	}
	if rec := postBody(mux, "/api/users/soulsync-profile", `{"sub":"nobody","profile":1}`, guard); rec.Code != http.StatusNotFound {
		t.Errorf("unknown user: %d, want 404", rec.Code)
	}
}

func TestPlaylistPreviewSendsEveryTrack(t *testing.T) {
	pl := soulsync.Playlist{Source: soulsync.SpotifyPublic, Name: "Long one"}
	for i := 1; i <= 63; i++ {
		pl.Tracks = append(pl.Tracks, soulsync.Track{TrackName: fmt.Sprintf("Song %d", i), ArtistName: "Someone"})
	}
	mux := http.NewServeMux()
	New(&fakeCatalog{}, &fakeCovers{}, &fakeSettings{}, adminAuth(), &fakeUsers{}, &fakeRequests{}, &fakeIssues{}, zerolog.Nop()).
		Playlists(&fakePlaylists{pl: pl}).Routes(mux)

	rec := postBody(mux, "/api/playlist/preview", `{"source":"spotify_public","url":"https://open.spotify.com/playlist/x"}`, sameOrigin)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body)
	}
	var out struct {
		TrackCount int `json:"trackCount"`
		Tracks     []struct {
			Title  string `json:"title"`
			Artist string `json:"artist"`
		} `json:"tracks"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	// The page lists the first ones and the rest on "Show all", so all of them are sent.
	if out.TrackCount != 63 || len(out.Tracks) != 63 || out.Tracks[62].Title != "Song 63" || out.Tracks[0].Artist != "Someone" {
		t.Errorf("count=%d tracks=%d, want all 63 in order", out.TrackCount, len(out.Tracks))
	}
}
