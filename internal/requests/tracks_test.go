package requests

import (
	"context"
	"errors"
	"testing"

	"github.com/Miista/soulseerr/internal/catalog"
	"github.com/Miista/soulseerr/internal/soulsync"
)

const (
	recAirbag  = "4a7fea2e-545b-4c63-bc9a-9943cc3a29d7"
	recParanoi = "3b9f0f88-1f3e-4a0e-9d4e-111111111111"
	recLucky   = "5c1e2a90-7c6f-4f8e-8a3e-222222222222"
)

// fakeAlbums is the catalog's album detail: a compilation with a guest track.
type fakeAlbums struct {
	d     catalog.Detail
	err   error
	reads int
}

func (f *fakeAlbums) Detail(_ context.Context, id string) (catalog.Detail, error) {
	f.reads++
	if f.err != nil {
		return catalog.Detail{}, f.err
	}
	d := f.d
	d.ID = id
	return d, nil
}

func compilation() catalog.Detail {
	d := catalog.Detail{MetadataOK: true, Released: "2025-10-03"}
	d.Title, d.Artist, d.Type, d.SecondaryTypes = "Julemusik 2025", "Various Artists", "Album", []string{"Compilation"}
	d.Tracks = catalog.TrackList{
		Source:  catalog.SourceEdition,
		Edition: &catalog.EditionInfo{ID: "9f0e1d2c-3b4a-4c5d-8e7f-000000000001", Date: "2025-10-03"},
		Tracks: []catalog.Track{
			{Disc: 1, Number: "1", Title: "Tinka", Artist: "Burhan G", Recording: recAirbag},
			{Disc: 1, Number: "2", Title: "Unknown recording"}, // no recording: cannot be picked
			{Disc: 1, Number: "19", Title: "Guld Jul", Artist: "Gulddreng", Recording: recLucky},
			{Disc: 1, Number: "20", Title: "Den Himmelblå", Artist: "Shu-Bi-Dua", Recording: recParanoi},
		},
	}
	return d
}

func trRig(t *testing.T) (*Service, *fakeSoulSync, *fakeAlbums, *fakeLinks) {
	t.Helper()
	s, ss, _, links := plRigLinks(t)
	a := &fakeAlbums{d: compilation()}
	s.SetAlbums(a)
	return s, ss, a, links
}

func TestTracksFromAUserWaitForAnApproverThenGoToTheirWishlist(t *testing.T) {
	s, ss, _, _ := trRig(t)
	out, err := s.SubmitTracks(context.Background(), alice, album1, []string{recParanoi, recLucky})
	if err != nil {
		t.Fatal(err)
	}
	r := out.Record
	if out.Result != string(ResultPending) || r.Kind != KindTracks || r.Tracks != 2 || r.Title != "Julemusik 2025" || r.Artist != "Various Artists" {
		t.Fatalf("got %+v", out)
	}
	if r.ReleaseGroup() != album1 || r.Subject() != "2 tracks from Julemusik 2025" {
		t.Errorf("release group %q, subject %q", r.ReleaseGroup(), r.Subject())
	}
	if len(ss.wishes) != 0 {
		t.Fatal("nothing may reach SoulSync before an approval")
	}

	// The same tracks in another order are the same request.
	again, err := s.SubmitTracks(context.Background(), bob, album1, []string{recLucky, recParanoi})
	if err != nil || again.Record.ID != r.ID {
		t.Fatalf("second ask: %+v, %v", again, err)
	}

	done, err := s.Approve(context.Background(), anna, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Result != string(catalog.RequestAdded) || done.Record.Target != "2" {
		t.Errorf("approved = %+v", done)
	}
	// alice's wishlist (profile 2 by name), not anna's, with the album as MusicBrainz has it.
	if len(ss.addedFor) != 1 || ss.addedFor[0] != 2 {
		t.Fatalf("made for %v", ss.addedFor)
	}
	w := ss.wishes[0]
	if w.Album != "Julemusik 2025" || w.AlbumArtist != "Various Artists" || w.ReleaseID != "9f0e1d2c-3b4a-4c5d-8e7f-000000000001" ||
		w.TrackTotal != 4 || len(w.SecondaryTypes) != 1 {
		t.Errorf("wish = %+v", w)
	}
	// Album order, whatever order they were picked in, with each track's own artist.
	if len(w.Tracks) != 2 || w.Tracks[0].Recording != recLucky || w.Tracks[0].Number != 19 || w.Tracks[0].Artist != "Gulddreng" ||
		w.Tracks[1].Recording != recParanoi || w.Tracks[1].Number != 20 {
		t.Errorf("tracks = %+v", w.Tracks)
	}
}

func TestOneTrackIsNamedByItself(t *testing.T) {
	s, _, _, _ := trRig(t)
	out, err := s.SubmitTracks(context.Background(), alice, album1, []string{recAirbag})
	if err != nil {
		t.Fatal(err)
	}
	if out.Record.Subject() != "Tinka" {
		t.Errorf("subject = %q", out.Record.Subject())
	}
}

func TestAnApproversTracksGoStraightThroughAndABusyRunStillCounts(t *testing.T) {
	s, ss, _, _ := trRig(t)
	ss.addErr = soulsync.ErrBusy
	out, err := s.SubmitTracks(context.Background(), root, album1, []string{recAirbag})
	if err != nil {
		t.Fatal(err)
	}
	if out.Record.State != Approved || !out.Record.AutoApproved || out.Result != string(catalog.RequestAddedUnsearched) || out.Record.Target != "1" {
		t.Errorf("got %+v", out)
	}
}

func TestTracksTheAlbumDoesNotHaveAreRefused(t *testing.T) {
	s, ss, _, _ := trRig(t)
	for name, picks := range map[string][]string{
		"none":      {},
		"not on it": {recAirbag, "6d2e3b4c-0000-4000-8000-333333333333"},
		"not an ID": {"airbag"},
		"too many":  make([]string, maxPick+1),
	} {
		if _, err := s.SubmitTracks(context.Background(), alice, album1, picks); !errors.Is(err, ErrBadTracks) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, err := s.SubmitTracks(context.Background(), alice, "not-an-album", []string{recAirbag}); !errors.Is(err, catalog.ErrInvalidID) {
		t.Errorf("bad album: %v", err)
	}
	list, _ := s.List(root, ScopeAll)
	if len(list) != 0 || len(ss.wishes) != 0 {
		t.Errorf("nothing should be recorded or sent: %d records, %d wishes", len(list), len(ss.wishes))
	}
}

func TestTracksNeedTheAlbumsDetailsAndSoulSync(t *testing.T) {
	s, ss, a, _ := trRig(t)
	a.d.MetadataOK = false
	if _, err := s.SubmitTracks(context.Background(), alice, album1, []string{recAirbag}); !errors.Is(err, catalog.ErrNotInMetadata) {
		t.Errorf("no metadata: %v", err)
	}
	ss.enabled = false
	if _, err := s.SubmitTracks(context.Background(), alice, album1, []string{recAirbag}); !errors.Is(err, catalog.ErrRequestsDisabled) {
		t.Errorf("no SoulSync: %v", err)
	}
	s.SetAlbums(nil)
	ss.enabled = true
	if s.TracksEnabled() {
		t.Error("no album reader, no track requests")
	}
}

func TestTracksForSomeoneWithNoProfileStayPending(t *testing.T) {
	s, ss, _, _ := trRig(t)
	out, _ := s.SubmitTracks(context.Background(), bob, album1, []string{recAirbag})
	var noProfile *NoProfileError
	if _, err := s.Approve(context.Background(), anna, out.Record.ID); !errors.As(err, &noProfile) {
		t.Fatalf("err = %v", err)
	}
	if rec, _ := s.Store().Get(out.Record.ID); rec.State != Pending || len(ss.wishes) != 0 {
		t.Errorf("state %s, wishes %d", rec.State, len(ss.wishes))
	}
}

func TestATrackRequestSurvivesARoundTripThroughTheStore(t *testing.T) {
	s, _, _, _ := trRig(t)
	out, _ := s.SubmitTracks(context.Background(), alice, album1, []string{recAirbag, recLucky})
	rec, err := s.Store().Get(out.Record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Wish == nil || len(rec.Wish.Tracks) != 2 || rec.Wish.Tracks[1].Title != "Guld Jul" || rec.Wish.AlbumID != album1 {
		t.Errorf("stored wish = %+v", rec.Wish)
	}
	// An album request for the same album is not blocked by it.
	if _, found, _ := s.Store().PendingFor(album1); found {
		t.Error("a track request must not count as the album's pending request")
	}
}
