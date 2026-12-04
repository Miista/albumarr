package catalog

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/Miista/soulseerr/internal/coverart"
	"github.com/Miista/soulseerr/internal/lidarrmeta"
	"github.com/Miista/soulseerr/internal/musicbrainz"
	"github.com/Miista/soulseerr/internal/soulsync"
)

const (
	id1 = "b1392450-e666-3926-a536-22c65f834433"
	id2 = "59f47b29-50dd-4335-a81b-02297c790208"
	id3 = "00000000-0000-0000-0000-000000000003"
)

func TestYear(t *testing.T) {
	for in, want := range map[string]int{"1997": 1997, "1997-05-21": 1997, "2001-10": 2001, "": 0, "97": 0, "abcd": 0, "19x7": 0, "-199": 0} {
		if got := year(in); got != want {
			t.Errorf("year(%q) = %d, want %d", in, got, want)
		}
	}
}

// --- fakes ---

type fakeSearch struct {
	hits    []musicbrainz.Hit
	artists []musicbrainz.ArtistHit
	total   int // total matches; defaults to len(hits)
	err     error
	limit   int
	offset  int
	calls   int
}

func (f *fakeSearch) Search(_ context.Context, _ string, limit, offset int) (musicbrainz.Page, error) {
	f.calls++
	f.limit, f.offset = limit, offset
	total := f.total
	if total == 0 {
		total = len(f.hits)
	}
	return musicbrainz.Page{Hits: f.hits, Total: total}, f.err
}

func (f *fakeSearch) SearchArtists(context.Context, string, int) ([]musicbrainz.ArtistHit, error) {
	f.calls++
	return f.artists, f.err
}

type fakeMeta struct {
	album  lidarrmeta.Album
	artist lidarrmeta.Artist
	err    error
	calls  int
}

func (f *fakeMeta) Album(context.Context, string) (lidarrmeta.Album, error) {
	f.calls++
	return f.album, f.err
}

func (f *fakeMeta) Artist(context.Context, string) (lidarrmeta.Artist, error) {
	f.calls++
	return f.artist, f.err
}

// fakeLib is SoulSync's library check: what is owned, by "name|artist".
type fakeLib struct {
	owned       map[string]bool
	err         error
	calls       int
	albumsAsked []soulsync.Named
	tracksAsked []soulsync.Named
}

func (f *fakeLib) LibraryCheck(_ context.Context, albums, tracks []soulsync.Named) ([]bool, []bool, error) {
	f.calls++
	f.albumsAsked, f.tracksAsked = albums, tracks
	if f.err != nil {
		return nil, nil, f.err
	}
	a := make([]bool, len(albums))
	for i, x := range albums {
		a[i] = f.owned[x.Name+"|"+x.Artist]
	}
	t := make([]bool, len(tracks))
	for i, x := range tracks {
		t[i] = f.owned[x.Name+"|"+x.Artist]
	}
	return a, t, nil
}

func hit(id, title string) musicbrainz.Hit {
	return musicbrainz.Hit{ID: id, Title: title, Artist: "Radiohead", ArtistID: "artist-1", Type: "Album", SecondaryTypes: []string{}, FirstReleaseDate: "1997-05-21"}
}

// --- search ---

func TestSearchMapsHitsAndLeavesTheLibraryToOwned(t *testing.T) {
	fs := &fakeSearch{hits: []musicbrainz.Hit{hit(id1, "OK Computer"), hit(id2, "Kid A")}}
	lib := &fakeLib{owned: map[string]bool{"OK Computer|Radiohead": true}}
	res, err := New(fs, &fakeMeta{}, lib).Search(context.Background(), "x", 0)
	if err != nil {
		t.Fatal(err)
	}
	// A name match on the album says nothing about its tracks, so no chip here:
	// the page asks Owned once the results show.
	if !res.LibraryOK || len(res.Albums) != 2 || res.Albums[0].Status != StatusNone || lib.calls != 0 {
		t.Fatalf("got %+v, %d library calls", res, lib.calls)
	}
	if res, _ := New(fs, &fakeMeta{}, nil).Search(context.Background(), "x", 0); res.LibraryOK {
		t.Error("without SoulSync the library is not there to ask")
	}
	a := res.Albums[0]
	if a.ID != id1 || a.Artist != "Radiohead" || a.Year != 1997 || a.Type != "Album" || a.Cover != "/api/cover/"+id1 {
		t.Errorf("fields not mapped: %+v", a)
	}
	if fs.limit != PageSize || fs.offset != 0 {
		t.Errorf("search asked for limit=%d offset=%d, want %d and 0", fs.limit, fs.offset, PageSize)
	}
}

// metaByID answers each album with its own title and tracks.
type metaByID map[string]lidarrmeta.Album

func (m metaByID) Album(_ context.Context, id string) (lidarrmeta.Album, error) {
	a, ok := m[id]
	if !ok {
		return lidarrmeta.Album{}, lidarrmeta.ErrNotFound
	}
	return a, nil
}
func (m metaByID) Artist(context.Context, string) (lidarrmeta.Artist, error) {
	return lidarrmeta.Artist{}, lidarrmeta.ErrNotFound
}

func TestOwnedCountsEachAlbumsTracksInOneQuestion(t *testing.T) {
	kidA := okcMeta()
	kidA.Title = "Kid A"
	kidA.Editions = []lidarrmeta.Edition{{ID: "k", Tracks: []lidarrmeta.Track{
		{Disc: 1, Position: 1, Title: "Everything in Its Right Place", Artist: "Radiohead"},
		{Disc: 1, Position: 2, Title: "Kid A", Artist: "Radiohead"},
	}}}
	bare := okcMeta()
	bare.Title, bare.Editions = "No List", nil
	meta := metaByID{id1: okcMeta(), id2: kidA, id3: bare}
	lib := &fakeLib{owned: map[string]bool{
		"OK Computer|Radiohead": true, "Airbag|Radiohead": true, // the album's name, and one of its two tracks
		"Everything in Its Right Place|Radiohead": true, "Kid A|Radiohead": true, // every track
		"No List|Radiohead": true, // no track list: the album's own answer
	}}
	got, ok := New(&fakeSearch{}, meta, lib).Owned(context.Background(),
		[]string{id1, id2, id3, id1, "not-an-id", "11111111-1111-4111-8111-999999999999"})
	if !ok || lib.calls != 1 {
		t.Fatalf("ok=%v, %d library calls: one question for everything", ok, lib.calls)
	}
	want := map[string]Ownership{
		id1: {Have: 1, Total: 2},
		id2: {Have: 2, Total: 2, Complete: true},
		id3: {Complete: true},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v: an unknown album, a bad ID and a repeat are left out", got)
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s: %+v, want %+v", id, got[id], w)
		}
	}
}

func TestOwnedWithoutALibraryIsNoAnswer(t *testing.T) {
	meta := metaByID{id1: okcMeta()}
	for name, lib := range map[string]Library{
		"the check fails": &fakeLib{err: errors.New("boom")},
		"no SoulSync":     nil,
	} {
		if got, ok := New(&fakeSearch{}, meta, lib).Owned(context.Background(), []string{id1}); ok || len(got) != 0 {
			t.Errorf("%s: %+v, %v", name, got, ok)
		}
	}
	ids := make([]string, MaxOwned+10)
	for i := range ids {
		ids[i] = fmt.Sprintf("11111111-1111-4111-8111-%012d", i)
	}
	lib := &fakeLib{}
	New(&fakeSearch{}, metaByID{}, lib).Owned(context.Background(), ids)
	if lib.calls != 0 {
		t.Error("albums the metadata service does not know need no question")
	}
}

func TestSearchFailsWhenMusicBrainzFails(t *testing.T) {
	boom := errors.New("boom")
	if _, err := New(&fakeSearch{err: boom}, &fakeMeta{}, &fakeLib{}).Search(context.Background(), "x", 0); !errors.Is(err, boom) {
		t.Errorf("err = %v, want boom", err)
	}
}

func TestSearchPaging(t *testing.T) {
	page := func(n int) []musicbrainz.Hit {
		out := make([]musicbrainz.Hit, n)
		for i := range out {
			out[i] = hit(id3, "x")
		}
		return out
	}
	cases := []struct {
		name     string
		offset   int
		got      int
		total    int
		wantMore bool
	}{
		{"first page of many", 0, PageSize, 60, true},
		{"middle page", PageSize, PageSize, 60, true},
		{"last page exactly full", 2 * PageSize, PageSize, 3 * PageSize, false},
		{"last page partly full", 48, 12, 60, false},
		{"a single page", 0, 5, 5, false},
		{"no results", 0, 0, 0, false},
		{"an empty page never offers more", 24, 0, 60, false},
		{"the page cap stops the button", MaxOffset, PageSize, 5000, false},
		{"one page before the cap still offers more", MaxOffset - PageSize, PageSize, 5000, true},
	}
	for _, c := range cases {
		fs := &fakeSearch{hits: page(c.got), total: c.total}
		res, err := New(fs, &fakeMeta{}, &fakeLib{}).Search(context.Background(), "x", c.offset)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if res.HasMore != c.wantMore {
			t.Errorf("%s: HasMore = %v, want %v", c.name, res.HasMore, c.wantMore)
		}
		if fs.offset != c.offset {
			t.Errorf("%s: asked MusicBrainz for offset %d, want %d", c.name, fs.offset, c.offset)
		}
	}
}

func TestSearchRejectsOffsetsOutsideTheCap(t *testing.T) {
	fs := &fakeSearch{}
	c := New(fs, &fakeMeta{}, &fakeLib{})
	for _, off := range []int{-1, -24, MaxOffset + 1, MaxOffset + PageSize, 1 << 30} {
		if _, err := c.Search(context.Background(), "x", off); !errors.Is(err, ErrInvalidOffset) {
			t.Errorf("offset %d: err = %v, want ErrInvalidOffset", off, err)
		}
	}
	if fs.calls != 0 {
		t.Errorf("rejected offsets reached MusicBrainz %d times", fs.calls)
	}
	if _, err := c.Search(context.Background(), "x", MaxOffset); err != nil {
		t.Errorf("the last allowed offset was rejected: %v", err)
	}
}

// --- detail ---

func okcMeta() lidarrmeta.Album {
	tr := func(n int, title string) lidarrmeta.Track {
		return lidarrmeta.Track{Disc: 1, Number: string(rune('0' + n)), Position: n, Title: title, DurationMs: 1000 * n,
			Recording: "rec-" + title, Artist: "Radiohead"}
	}
	return lidarrmeta.Album{
		ID: id1, Title: "OK Computer", Artist: "Radiohead", ArtistID: "artist-1", Type: "Album", SecondaryTypes: []string{},
		ReleaseDate: "1997-05-21", Genres: []string{"Rock"}, RatingValue: 9.1, RatingVotes: 89,
		Editions: []lidarrmeta.Edition{
			{ID: "e1", Date: "1997-06-16", Country: "GB", Label: "Parlophone", Format: "CD", Tracks: []lidarrmeta.Track{tr(1, "Airbag"), tr(2, "Paranoid Android")}},
			{ID: "e2", Date: "1998", Tracks: []lidarrmeta.Track{tr(1, "Airbag"), tr(2, "Paranoid Android")}},
			{ID: "e3", Date: "2017", Tracks: []lidarrmeta.Track{tr(1, "a"), tr(2, "b"), tr(3, "c")}},
		},
	}
}

func TestDetailUsesAnEditionsTracksAndMarksWhatIsOwned(t *testing.T) {
	lib := &fakeLib{owned: map[string]bool{"Airbag|Radiohead": true}}
	d, err := New(&fakeSearch{}, &fakeMeta{album: okcMeta()}, lib).Detail(context.Background(), id1)
	if err != nil {
		t.Fatal(err)
	}
	if !d.MetadataOK || !d.LibraryOK || d.Title != "OK Computer" || d.Artist != "Radiohead" || d.Year != 1997 || d.Released != "1997-05-21" {
		t.Errorf("descriptive fields wrong: %+v", d)
	}
	if d.Rating == nil || d.Rating.Value != 9.1 || d.Rating.Votes != 89 || len(d.Genres) != 1 {
		t.Errorf("rating or genres wrong: %+v", d)
	}
	if d.MusicBrainzURL != "https://musicbrainz.org/release-group/"+id1 || d.Cover != "/api/cover/"+id1 {
		t.Errorf("links wrong: %q %q", d.MusicBrainzURL, d.Cover)
	}
	tl := d.Tracks
	if tl.Source != SourceEdition || len(tl.Tracks) != 2 || tl.Edition == nil || tl.Edition.ID != "e1" || tl.Edition.EditionsTotal != 3 || tl.Edition.Date != "1997-06-16" {
		t.Fatalf("track list should come from the most common, earliest edition: %+v", tl)
	}
	if h := tl.Tracks; h[0].HasFile == nil || !*h[0].HasFile || h[1].HasFile == nil || *h[1].HasFile {
		t.Errorf("file state wrong: %+v", h)
	}
	if tl.Tracks[0].Recording != "rec-Airbag" || tl.Tracks[0].Artist != "" {
		t.Errorf("a track keeps its recording, and an artist only when it is not the album's: %+v", tl.Tracks[0])
	}
	// One of two tracks: in the library in part, so still something to ask for.
	if d.Status != StatusNone || d.Library == nil || d.Library.TracksHave != 1 || d.Library.TracksTotal != 2 {
		t.Errorf("status %q, library %+v", d.Status, d.Library)
	}
	if lib.calls != 1 || len(lib.albumsAsked) != 1 || lib.albumsAsked[0] != (soulsync.Named{Name: "OK Computer", Artist: "Radiohead"}) {
		t.Errorf("one question for the album and its tracks: %d calls, %+v", lib.calls, lib.albumsAsked)
	}
}

func TestAnAlbumIsAvailableOnlyWhenEveryTrackIs(t *testing.T) {
	for name, tc := range map[string]struct {
		owned map[string]bool
		want  Status
	}{
		"every track":                    {map[string]bool{"Airbag|Radiohead": true, "Paranoid Android|Radiohead": true}, StatusAvailable},
		"the album's name but one track": {map[string]bool{"OK Computer|Radiohead": true, "Airbag|Radiohead": true}, StatusNone},
		"nothing":                        {map[string]bool{}, StatusNone},
	} {
		d, _ := New(&fakeSearch{}, &fakeMeta{album: okcMeta()}, &fakeLib{owned: tc.owned}).Detail(context.Background(), id1)
		if d.Status != tc.want {
			t.Errorf("%s: status %q, want %q", name, d.Status, tc.want)
		}
	}
	// Without a track list the album's own answer is all there is.
	m := okcMeta()
	m.Editions = nil
	d, _ := New(&fakeSearch{}, &fakeMeta{album: m}, &fakeLib{owned: map[string]bool{"OK Computer|Radiohead": true}}).Detail(context.Background(), id1)
	if d.Status != StatusAvailable {
		t.Errorf("no track list: status %q", d.Status)
	}
}

func TestACompilationsTracksAreAskedAboutUnderTheirOwnArtist(t *testing.T) {
	m := okcMeta()
	m.Title, m.Artist = "Julemusik 2021", "Various Artists"
	m.Editions = []lidarrmeta.Edition{{ID: "r", Tracks: []lidarrmeta.Track{
		{Disc: 1, Position: 1, Title: "Tinka", Artist: "Burhan G", Recording: "r1"},
		{Disc: 1, Position: 2, Title: "Untitled", Artist: "Various Artists", Recording: "r2"},
	}}}
	lib := &fakeLib{owned: map[string]bool{"Tinka|Burhan G": true}}
	d, _ := New(&fakeSearch{}, &fakeMeta{album: m}, lib).Detail(context.Background(), id1)
	if got := lib.tracksAsked; len(got) != 2 || got[0].Artist != "Burhan G" || got[1].Artist != "Various Artists" {
		t.Errorf("asked %+v", got)
	}
	if !*d.Tracks.Tracks[0].HasFile || d.Tracks.Tracks[0].Artist != "Burhan G" {
		t.Errorf("track = %+v", d.Tracks.Tracks[0])
	}
}

func TestDetailKeepsWorkingWhenASourceIsDown(t *testing.T) {
	t.Run("metadata service down", func(t *testing.T) {
		lib := &fakeLib{}
		d, err := New(&fakeSearch{}, &fakeMeta{err: errors.New("boom")}, lib).Detail(context.Background(), id1)
		if err != nil || d.MetadataOK || d.LibraryOK || len(d.Tracks.Tracks) != 0 || d.Tracks.Source != SourceNone || d.MusicBrainzURL == "" {
			t.Errorf("got %+v, %v", d, err)
		}
	})
	t.Run("library down: no status, tracks still show", func(t *testing.T) {
		d, err := New(&fakeSearch{}, &fakeMeta{album: okcMeta()}, &fakeLib{err: errors.New("boom")}).Detail(context.Background(), id1)
		if err != nil || !d.MetadataOK || d.LibraryOK || d.Status != StatusNone || d.Library != nil || len(d.Tracks.Tracks) != 2 || d.Tracks.Tracks[0].HasFile != nil {
			t.Errorf("got %+v, %v", d, err)
		}
	})
}

func TestDetailWithoutVotesHasNoRating(t *testing.T) {
	m := okcMeta()
	m.RatingValue, m.RatingVotes = 0, 0
	m.Genres = nil
	d, _ := New(&fakeSearch{}, &fakeMeta{album: m}, &fakeLib{}).Detail(context.Background(), id1)
	if d.Rating != nil || d.Genres == nil {
		t.Errorf("an unrated album must have no rating and genres must be [] not null: %+v", d)
	}
}

func TestDetailRejectsInvalidIDsWithoutCallingAnyone(t *testing.T) {
	meta, lib := &fakeMeta{}, &fakeLib{}
	c := New(&fakeSearch{}, meta, lib)
	for _, id := range []string{"", "nope", "../../x", id1 + "/../x", id1 + "?x=1", "B1392450-E666-3926-A536-22C65F834433"} {
		if _, err := c.Detail(context.Background(), id); !errors.Is(err, ErrInvalidID) {
			t.Errorf("Detail(%q): err = %v, want ErrInvalidID", id, err)
		}
	}
	if meta.calls != 0 || lib.calls != 0 {
		t.Errorf("invalid IDs reached the sources: meta=%d lib=%d", meta.calls, lib.calls)
	}
}

func TestEditionTracksAreNumberedByPositionNotByVinylNumbering(t *testing.T) {
	m := okcMeta()
	m.Editions = []lidarrmeta.Edition{{ID: "tape", Date: "1997", Tracks: []lidarrmeta.Track{
		{Disc: 1, Number: "A1", Position: 1, Title: "Airbag"},
		{Disc: 1, Number: "B1", Position: 2, Title: "Paranoid Android"},
	}}}
	d, _ := New(&fakeSearch{}, &fakeMeta{album: m}, &fakeLib{}).Detail(context.Background(), id1)
	if got := d.Tracks.Tracks; len(got) != 2 || got[0].Number != "1" || got[1].Number != "2" {
		t.Errorf("tracks should be numbered 1, 2, not A1, B1: %+v", got)
	}
}

// --- artists ---

func TestSearchArtistsKeepsTheStrongMatchesOnly(t *testing.T) {
	fs := &fakeSearch{artists: []musicbrainz.ArtistHit{
		{ID: "a1", Name: "Ed Sheeran", Type: "Person", Disambiguation: "UK singer", Country: "GB", Score: 100},
		{ID: "a2", Name: "Ed Sheeran", Score: 50},
		{ID: "a3", Name: "Eddie", Score: 49},
	}}
	got, err := New(fs, &fakeMeta{}, &fakeLib{}).SearchArtists(context.Background(), "ed sheeran")
	if err != nil || len(got) != 2 || got[0].ID != "a1" || got[0].Name != "Ed Sheeran" || got[0].Disambiguation != "UK singer" || got[1].ID != "a2" {
		t.Errorf("got %+v, %v", got, err)
	}
	if _, err := New(&fakeSearch{err: errors.New("down")}, &fakeMeta{}, &fakeLib{}).SearchArtists(context.Background(), "x"); err == nil {
		t.Error("a failing search must be an error")
	}
}

const edSheeran = "b8a7c51f-362c-4dcb-a259-bc6e0095f0a6"

func artistMeta() lidarrmeta.Artist {
	return lidarrmeta.Artist{ID: edSheeran, Name: "Ed Sheeran", Type: "Person", Albums: []lidarrmeta.ArtistAlbum{
		{ID: id1, Title: "÷", Type: "Album", SecondaryTypes: []string{}, ReleaseDate: "2017-03-03"},
		{ID: id2, Title: "×", Type: "Album", SecondaryTypes: []string{}, ReleaseDate: "2014-06-20"},
		{ID: id3, Title: "Live at Wembley", Type: "Album", SecondaryTypes: []string{"Live"}, ReleaseDate: "2019-01-01"},
		{ID: "11111111-1111-4111-8111-111111111111", Title: "Sing", Type: "Single", SecondaryTypes: []string{}, ReleaseDate: "2014-04-07"},
		{ID: "11111111-1111-4111-8111-111111111112", Title: "Undated EP", Type: "EP", SecondaryTypes: []string{}},
		{ID: "11111111-1111-4111-8111-111111111113", Title: "A Broadcast", Type: "Broadcast", SecondaryTypes: []string{}, ReleaseDate: "2012-01-01"},
	}}
}

func TestArtistListsTheirAlbumsNewestFirstInGroups(t *testing.T) {
	lib := &fakeLib{owned: map[string]bool{"÷|Ed Sheeran": true}}
	page, err := New(&fakeSearch{}, &fakeMeta{artist: artistMeta()}, lib).Artist(context.Background(), edSheeran)
	if err != nil {
		t.Fatal(err)
	}
	if page.Name != "Ed Sheeran" || !page.LibraryOK || len(page.Albums) != 6 {
		t.Fatalf("page: %+v", page)
	}
	var order []string
	for _, a := range page.Albums {
		order = append(order, a.Title)
	}
	if want := []string{"Live at Wembley", "÷", "×", "Sing", "A Broadcast", "Undated EP"}; !reflect.DeepEqual(order, want) {
		t.Errorf("order %v, want newest first with the undated last: %v", order, want)
	}
	byTitle := map[string]Album{}
	for _, a := range page.Albums {
		byTitle[a.Title] = a
	}
	for title, want := range map[string]string{"÷": "albums", "×": "albums", "Live at Wembley": "more", "Sing": "singles", "Undated EP": "eps", "A Broadcast": "more"} {
		if byTitle[title].Group != want {
			t.Errorf("%s is in %q, want %q", title, byTitle[title].Group, want)
		}
	}
	// What is owned is the page's to ask (Owned), as for a search.
	if byTitle["÷"].Status != StatusNone || lib.calls != 0 {
		t.Errorf("status %q, %d library calls", byTitle["÷"].Status, lib.calls)
	}
}

func TestArtistErrors(t *testing.T) {
	if _, err := New(&fakeSearch{}, &fakeMeta{}, &fakeLib{}).Artist(context.Background(), "../x"); !errors.Is(err, ErrInvalidID) {
		t.Errorf("invalid id: %v", err)
	}
	if _, err := New(&fakeSearch{}, &fakeMeta{err: lidarrmeta.ErrNotFound}, &fakeLib{}).Artist(context.Background(), edSheeran); !errors.Is(err, ErrNotInMetadata) {
		t.Errorf("unknown artist: %v", err)
	}
	if _, err := New(&fakeSearch{}, &fakeMeta{err: errors.New("503")}, &fakeLib{}).Artist(context.Background(), edSheeran); !errors.Is(err, ErrUnavailable) {
		t.Errorf("metadata down: %v", err)
	}
}

type fakePhotos struct {
	data     []byte
	err      error
	gotID    string
	gotURL   string
	gotWidth int
	calls    int
}

func (f *fakePhotos) Photo(_ context.Context, id, rawURL string, width int) ([]byte, string, error) {
	f.calls++
	f.gotID, f.gotURL, f.gotWidth = id, rawURL, width
	return f.data, "image/jpeg", f.err
}

func metaWithImages(images ...lidarrmeta.ArtistImage) lidarrmeta.Artist {
	a := artistMeta()
	a.Images = images
	return a
}

func TestAnArtistPageOffersAPhotoOnlyWhenThereIsOneToShow(t *testing.T) {
	poster := lidarrmeta.ArtistImage{Type: "Poster", URL: "https://cdn.example/p.jpg"}
	cases := map[string]struct {
		meta   lidarrmeta.Artist
		photos Photos
		want   string
	}{
		"a poster and a fetcher": {metaWithImages(poster), &fakePhotos{}, "/api/artist/" + edSheeran + "/photo"},
		"no images":              {metaWithImages(), &fakePhotos{}, ""},
		"only a banner":          {metaWithImages(lidarrmeta.ArtistImage{Type: "Banner", URL: "x"}), &fakePhotos{}, ""},
		"no fetcher":             {metaWithImages(poster), nil, ""},
	}
	for name, c := range cases {
		cat := New(&fakeSearch{}, &fakeMeta{artist: c.meta}, &fakeLib{})
		if c.photos != nil {
			cat.SetPhotos(c.photos)
		}
		page, err := cat.Artist(context.Background(), edSheeran)
		if err != nil || page.Photo != c.want {
			t.Errorf("%s: photo %q, %v", name, page.Photo, err)
		}
	}
}

func TestArtistPhotoUsesTheAddressTheMetadataServiceGave(t *testing.T) {
	fp := &fakePhotos{data: []byte("jpeg")}
	cat := New(&fakeSearch{}, &fakeMeta{artist: metaWithImages(lidarrmeta.ArtistImage{Type: "Poster", URL: "https://cdn.example/p.jpg"})}, &fakeLib{})
	cat.SetPhotos(fp)
	data, ct, err := cat.ArtistPhoto(context.Background(), edSheeran, PhotoFull)
	if err != nil || string(data) != "jpeg" || ct != "image/jpeg" || fp.gotID != edSheeran || fp.gotURL != "https://cdn.example/p.jpg" || fp.gotWidth != PhotoFull {
		t.Errorf("%q %q %v, asked for %q %q at %d", data, ct, err, fp.gotID, fp.gotURL, fp.gotWidth)
	}
	if _, _, err := cat.ArtistPhoto(context.Background(), edSheeran, PhotoThumb); err != nil || fp.gotWidth != PhotoThumb {
		t.Errorf("the thumbnail size is passed on: %v, %d", err, fp.gotWidth)
	}
	fp.calls = 0
	if _, _, err := cat.ArtistPhoto(context.Background(), edSheeran, 123); !errors.Is(err, coverart.ErrInvalid) || fp.calls != 0 {
		t.Errorf("any other size is refused before anything is fetched: %v, %d calls", err, fp.calls)
	}
}

func TestArtistPhotoErrors(t *testing.T) {
	poster := lidarrmeta.ArtistImage{Type: "Poster", URL: "https://cdn.example/p.jpg"}
	fp := &fakePhotos{}
	catWith := func(m *fakeMeta, photos Photos) *Catalog {
		c := New(&fakeSearch{}, m, &fakeLib{})
		if photos != nil {
			c.SetPhotos(photos)
		}
		return c
	}
	if _, _, err := catWith(&fakeMeta{}, fp).ArtistPhoto(context.Background(), "../x", PhotoFull); !errors.Is(err, ErrInvalidID) || fp.calls != 0 {
		t.Errorf("invalid id: %v", err)
	}
	if _, _, err := catWith(&fakeMeta{artist: metaWithImages(poster)}, nil).ArtistPhoto(context.Background(), edSheeran, PhotoFull); !errors.Is(err, coverart.ErrNoCover) {
		t.Errorf("no fetcher: %v", err)
	}
	if _, _, err := catWith(&fakeMeta{artist: metaWithImages()}, fp).ArtistPhoto(context.Background(), edSheeran, PhotoFull); !errors.Is(err, coverart.ErrNoCover) || fp.calls != 0 {
		t.Errorf("no image: %v, %d calls", err, fp.calls)
	}
	if _, _, err := catWith(&fakeMeta{err: lidarrmeta.ErrNotFound}, fp).ArtistPhoto(context.Background(), edSheeran, PhotoFull); !errors.Is(err, coverart.ErrNoCover) {
		t.Errorf("unknown artist: %v", err)
	}
	if _, _, err := catWith(&fakeMeta{err: errors.New("503")}, fp).ArtistPhoto(context.Background(), edSheeran, PhotoFull); !errors.Is(err, ErrUnavailable) {
		t.Errorf("metadata down: %v", err)
	}
}
