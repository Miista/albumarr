package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/rs/zerolog"

	"github.com/Miista/albumarr/internal/auth"
	"github.com/Miista/albumarr/internal/requests"
	"github.com/Miista/albumarr/internal/soulsync"
)

// fakePlaylists is SoulSync having read a playlist link as the given playlist.
type fakePlaylists struct{ pl soulsync.Playlist }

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
