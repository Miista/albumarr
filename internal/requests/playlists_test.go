package requests

import (
	"context"
	"errors"
	"testing"

	"github.com/Miista/albumarr/internal/auth"
	"github.com/Miista/albumarr/internal/catalog"
	"github.com/Miista/albumarr/internal/soulsync"
)

const spotifyLink = "https://open.spotify.com/playlist/37i9dQZF1DXcBWIGoYBM5M"

type fakeSoulSync struct {
	enabled  bool
	resolved int
	added    []soulsync.Playlist
	addErr   error
	readErr  error
}

func (f *fakeSoulSync) Enabled() bool { return f.enabled }
func (f *fakeSoulSync) Resolve(_ context.Context, source, link, id string) (soulsync.Playlist, error) {
	f.resolved++
	if f.readErr != nil {
		return soulsync.Playlist{}, f.readErr
	}
	return soulsync.Playlist{Source: source, Key: "a1b2c3d4e5f6", Name: "Today's Top Hits", Owner: "Spotify", URL: link,
		Tracks: []soulsync.Track{{TrackName: "One"}, {TrackName: "Two"}}}, nil
}
func (f *fakeSoulSync) Add(_ context.Context, p soulsync.Playlist) (string, error) {
	if f.addErr != nil && !errors.Is(f.addErr, soulsync.ErrBusy) {
		return "", f.addErr
	}
	f.added = append(f.added, p)
	return "42", f.addErr
}

func plRig(t *testing.T) (*Service, *fakeSoulSync, *fakeCatalog) {
	t.Helper()
	s, cat, _ := rig(t)
	ss := &fakeSoulSync{enabled: true}
	s.SetPlaylists(ss)
	return s, ss, cat
}

func TestPlaylistFromAUserWaitsForAnApprover(t *testing.T) {
	s, ss, cat := plRig(t)
	out, err := s.SubmitPlaylist(context.Background(), alice, soulsync.SpotifyPublic, spotifyLink, "")
	if err != nil {
		t.Fatal(err)
	}
	if out.Result != string(ResultPending) || out.Record.Kind != KindPlaylist {
		t.Fatalf("got %+v", out)
	}
	r := out.Record
	if r.AlbumID != "playlist:spotify_public:a1b2c3d4e5f6" || r.Title != "Today's Top Hits" || r.Artist != "Spotify" || r.Tracks != 2 || r.Link != spotifyLink {
		t.Errorf("record = %+v", r)
	}
	if len(ss.added) != 0 || cat.calls() != 0 {
		t.Error("nothing should reach SoulSync or Lidarr before an approval")
	}

	// A second ask for the same playlist is the same request.
	again, err := s.SubmitPlaylist(context.Background(), bob, soulsync.SpotifyPublic, spotifyLink, "")
	if err != nil || again.Record.ID != r.ID {
		t.Fatalf("second ask: %+v, %v", again, err)
	}
}

func TestApprovingAPlaylistSendsItToSoulSyncNotLidarr(t *testing.T) {
	s, ss, cat := plRig(t)
	out, _ := s.SubmitPlaylist(context.Background(), alice, soulsync.SpotifyPublic, spotifyLink, "")
	done, err := s.Approve(context.Background(), anna, out.Record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Result != string(catalog.RequestAdded) || done.Record.State != Approved || done.Record.Target != "42" {
		t.Errorf("approved = %+v", done)
	}
	if len(ss.added) != 1 || ss.added[0].Key != "a1b2c3d4e5f6" || len(ss.added[0].Tracks) != 2 {
		t.Errorf("SoulSync got %+v", ss.added)
	}
	if ss.resolved != 2 {
		t.Errorf("the link should be read again on approval, read %d times", ss.resolved)
	}
	if cat.calls() != 0 {
		t.Error("a playlist must never go to Lidarr")
	}
}

func TestAnApproversPlaylistGoesStraightThrough(t *testing.T) {
	s, ss, _ := plRig(t)
	out, err := s.SubmitPlaylist(context.Background(), anna, soulsync.SpotifyPublic, spotifyLink, "")
	if err != nil {
		t.Fatal(err)
	}
	if out.Record.State != Approved || !out.Record.AutoApproved || len(ss.added) != 1 {
		t.Errorf("got %+v, SoulSync got %d", out, len(ss.added))
	}
}

func TestAPlaylistWhosePipelineIsBusyIsApprovedButWaits(t *testing.T) {
	s, ss, _ := plRig(t)
	ss.addErr = soulsync.ErrBusy
	out, err := s.SubmitPlaylist(context.Background(), root, soulsync.SpotifyPublic, spotifyLink, "")
	if err != nil {
		t.Fatal(err)
	}
	if out.Result != string(catalog.RequestAddedUnsearched) || out.Record.Target != "42" {
		t.Errorf("got %+v", out)
	}
}

func TestAPlaylistSoulSyncCannotTakeStaysPending(t *testing.T) {
	s, ss, _ := plRig(t)
	out, _ := s.SubmitPlaylist(context.Background(), alice, soulsync.SpotifyPublic, spotifyLink, "")
	ss.addErr = soulsync.ErrUnavailable
	if _, err := s.Approve(context.Background(), anna, out.Record.ID); !errors.Is(err, soulsync.ErrUnavailable) {
		t.Fatalf("err = %v", err)
	}
	rec, _ := s.Store().Get(out.Record.ID)
	if rec.State != Pending {
		t.Errorf("state = %s, want pending", rec.State)
	}
}

func TestPlaylistsAreOffWithoutSoulSync(t *testing.T) {
	s, ss, _ := plRig(t)
	ss.enabled = false
	if _, err := s.SubmitPlaylist(context.Background(), root, soulsync.SpotifyPublic, spotifyLink, ""); !errors.Is(err, catalog.ErrRequestsDisabled) {
		t.Errorf("err = %v", err)
	}
	s.SetPlaylists(nil)
	if s.PlaylistsEnabled() {
		t.Error("no SoulSync, no playlists")
	}
}

func TestPlaylistsCheckTheSourceAndTheRole(t *testing.T) {
	s, ss, _ := plRig(t)
	if _, err := s.SubmitPlaylist(context.Background(), alice, "napster", spotifyLink, ""); !errors.Is(err, soulsync.ErrBadLink) {
		t.Errorf("unknown source: %v", err)
	}
	nobody := auth.Principal{Sub: "x", Role: auth.None}
	if _, err := s.SubmitPlaylist(context.Background(), nobody, soulsync.SpotifyPublic, spotifyLink, ""); !errors.Is(err, ErrForbidden) {
		t.Errorf("no role: %v", err)
	}
	if ss.resolved != 0 {
		t.Error("SoulSync should not be asked for a request that is refused anyway")
	}
}

func TestAnAlbumAndAPlaylistAreListedTogether(t *testing.T) {
	s, _, _ := plRig(t)
	submit(t, s, alice, album1)
	if _, err := s.SubmitPlaylist(context.Background(), alice, soulsync.SpotifyPublic, spotifyLink, ""); err != nil {
		t.Fatal(err)
	}
	list, err := s.List(alice, ScopeMine)
	if err != nil || len(list) != 2 {
		t.Fatalf("list = %v, %v", list, err)
	}
	kinds := map[Kind]bool{}
	for _, r := range list {
		kinds[r.Kind] = true
	}
	if !kinds[KindAlbum] || !kinds[KindPlaylist] {
		t.Errorf("kinds = %v", kinds)
	}
}
