// Package catalog is soulseerr's model of an album. What exists comes from two
// places: MusicBrainz answers searches (its ranking is the best), and Lidarr's
// hosted metadata service gives an album's details and track list in one
// cached call. What you have comes from SoulSync, which soulseerr is a front for:
// it says which albums and tracks are already in the library. Any one source
// being unreachable degrades the answer — a missing chip, a missing track list —
// instead of failing it.
package catalog

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"sync"

	"github.com/Miista/soulseerr/internal/coverart"
	"github.com/Miista/soulseerr/internal/lidarrmeta"
	"github.com/Miista/soulseerr/internal/musicbrainz"
	"github.com/Miista/soulseerr/internal/soulsync"
)

// ErrInvalidID is returned for an album ID that is not a MusicBrainz UUID.
var ErrInvalidID = errors.New("catalog: invalid album id")

// ErrInvalidOffset is returned for a search offset outside 0..MaxOffset.
var ErrInvalidOffset = errors.New("catalog: invalid search offset")

// ErrRequestsDisabled is returned when requesting is off: there is no SoulSync
// to send requests to.
var ErrRequestsDisabled = errors.New("catalog: requests are not enabled")

// ErrNotInMetadata means the metadata service does not know the album (a very
// new MusicBrainz entry may not have reached it yet), so there is no track list
// to request from.
var ErrNotInMetadata = errors.New("catalog: album is not in the metadata service")

// ErrUnavailable means the metadata service could not be reached.
var ErrUnavailable = errors.New("catalog: a required service is unavailable")

const (
	// PageSize is how many results one search request returns.
	PageSize = 24
	// MaxOffset is the furthest page a search can reach (ten pages): past that
	// a query is better refined than paged through, and it bounds the load put
	// on MusicBrainz.
	MaxOffset = 9 * PageSize
)

// Status is the chip shown on an album card. The empty value means nothing is
// known about it, which shows no chip.
type Status string

const (
	StatusNone      Status = ""
	StatusAvailable Status = "available" // SoulSync says it is in the library
	StatusPending   Status = "pending"   // asked for, waiting for an approver; set by the requests flow
)

// Album is one search result as the frontend renders it.
type Album struct {
	ID             string   `json:"id"` // MusicBrainz release-group ID
	Title          string   `json:"title"`
	Artist         string   `json:"artist"`
	ArtistID       string   `json:"artistId"`
	Type           string   `json:"type"`
	SecondaryTypes []string `json:"secondaryTypes"`
	Year           int      `json:"year,omitempty"`
	Cover          string   `json:"cover"`
	Status         Status   `json:"status"`
	Group          string   `json:"group,omitempty"` // on an artist's page: albums, eps, singles or more

	releaseDate string // for ordering an artist's page; not sent
}

// Searcher finds albums and artists by free text.
type Searcher interface {
	Search(ctx context.Context, term string, limit, offset int) (musicbrainz.Page, error)
	SearchArtists(ctx context.Context, term string, limit int) ([]musicbrainz.ArtistHit, error)
}

// Metadata supplies one album's details, editions and tracks, and an artist's
// release groups.
type Metadata interface {
	Album(ctx context.Context, id string) (lidarrmeta.Album, error)
	Artist(ctx context.Context, id string) (lidarrmeta.Artist, error)
}

// Photos fetches an artist's picture from the address the metadata service gave.
type Photos interface {
	Photo(ctx context.Context, artistID, rawURL string, width int) ([]byte, string, error)
}

// Library says what is already in the library, by name and artist (SoulSync's
// library check). The answers are in the order asked.
type Library interface {
	LibraryCheck(ctx context.Context, albums, tracks []soulsync.Named) (albumsIn, tracksIn []bool, err error)
}

// Catalog combines the sources.
type Catalog struct {
	search Searcher
	meta   Metadata
	lib    Library // nil: nothing is known about the library
	photos Photos  // nil: artists have no pictures
}

// New returns a Catalog. lib may be nil.
func New(search Searcher, meta Metadata, lib Library) *Catalog {
	return &Catalog{search: search, meta: meta, lib: lib}
}

// SearchResult is what a search returns. LibraryOK is false when the library
// could not be asked, in which case no album carries a status. HasMore says
// another page can be fetched with the next offset.
type SearchResult struct {
	Albums    []Album
	LibraryOK bool
	HasMore   bool
}

// Search finds one page of albums on MusicBrainz, starting at offset, and marks
// the ones already in the library.
func (c *Catalog) Search(ctx context.Context, term string, offset int) (SearchResult, error) {
	if offset < 0 || offset > MaxOffset {
		return SearchResult{}, ErrInvalidOffset
	}
	page, err := c.search.Search(ctx, term, PageSize, offset)
	if err != nil {
		return SearchResult{}, err
	}
	albums := make([]Album, 0, len(page.Hits))
	for _, h := range page.Hits {
		albums = append(albums, Album{
			ID: h.ID, Title: h.Title, Artist: h.Artist, ArtistID: h.ArtistID,
			Type: h.Type, SecondaryTypes: h.SecondaryTypes, Year: year(h.FirstReleaseDate),
			Cover: "/api/cover/" + h.ID,
		})
	}
	next := offset + len(page.Hits)
	// What is in the library is not asked here: a name match on the album alone
	// cannot tell a whole album from a few of its tracks, and asking track by
	// track for a page takes a moment. The page asks Owned once the results show.
	return SearchResult{
		Albums:    albums,
		LibraryOK: c.lib != nil,
		HasMore:   len(page.Hits) > 0 && next < page.Total && next <= MaxOffset,
	}, nil
}

// Detail is the album detail view. Title, Artist and the other descriptive
// fields are only set when MetadataOK; otherwise the frontend keeps what it
// already has from the search result. Status, Library and the tracks' HasFile
// need LibraryOK.
type Detail struct {
	Album
	Released       string       `json:"released,omitempty"`
	Disambiguation string       `json:"disambiguation,omitempty"`
	Overview       string       `json:"overview,omitempty"`
	Genres         []string     `json:"genres"`
	Rating         *Rating      `json:"rating,omitempty"`
	MusicBrainzURL string       `json:"musicbrainzUrl"`
	Library        *LibraryInfo `json:"library,omitempty"`
	LibraryOK      bool         `json:"libraryOk"`
	MetadataOK     bool         `json:"metadataOk"`
	CanRequest     bool         `json:"canRequest"` // set by whoever knows whether requesting is on
	Tracks         TrackList    `json:"trackList"`
}

// Rating is the community rating, out of 10.
type Rating struct {
	Value float64 `json:"value"`
	Votes int     `json:"votes"`
}

// LibraryInfo is how much of the album's track list is in the library.
type LibraryInfo struct {
	TracksHave  int `json:"tracksHave"`
	TracksTotal int `json:"tracksTotal"`
}

// Track is one track in an album's track list. HasFile is only set when the
// library could be asked.
type Track struct {
	Disc       int    `json:"disc"`
	Number     string `json:"number"`
	Title      string `json:"title"`
	DurationMs int    `json:"durationMs,omitempty"`
	HasFile    *bool  `json:"hasFile,omitempty"`
	// Recording is the MusicBrainz recording ID: what a track request names.
	// Empty when the source did not say, and then the track cannot be picked.
	Recording string `json:"recording,omitempty"`
	// Artist is the track's own artist when it is not the album's (a guest, or
	// anyone on a compilation). Empty means the album's.
	Artist string `json:"artist,omitempty"`
}

// TrackSource says where a track list came from.
type TrackSource string

const (
	SourceNone    TrackSource = ""        // no track list could be found
	SourceEdition TrackSource = "edition" // a representative edition of the album
)

// EditionInfo describes the edition a track list came from.
type EditionInfo struct {
	ID            string `json:"id,omitempty"` // the MusicBrainz release ID
	Date          string `json:"date,omitempty"`
	Country       string `json:"country,omitempty"`
	Label         string `json:"label,omitempty"`
	Format        string `json:"format,omitempty"`
	TrackCount    int    `json:"trackCount"`
	EditionsTotal int    `json:"editionsTotal"`
}

// TrackList is an album's tracks.
type TrackList struct {
	Source  TrackSource  `json:"source"`
	Edition *EditionInfo `json:"edition,omitempty"`
	Tracks  []Track      `json:"tracks"`
}

// Detail returns one album's details, track list and what of it is in the
// library. Failing sources are reported through MetadataOK and LibraryOK, not as
// an error; the only error is an invalid ID.
func (c *Catalog) Detail(ctx context.Context, id string) (Detail, error) {
	if !musicbrainz.ValidID(id) {
		return Detail{}, ErrInvalidID
	}
	d := Detail{
		Album:          Album{ID: id, SecondaryTypes: []string{}, Cover: "/api/cover/" + id},
		Genres:         []string{},
		MusicBrainzURL: "https://musicbrainz.org/release-group/" + id,
		Tracks:         TrackList{Tracks: []Track{}},
	}

	meta, merr := c.meta.Album(ctx, id)
	if merr != nil {
		return d, nil
	}
	d.MetadataOK = true
	d.Title, d.Artist, d.ArtistID, d.Type, d.SecondaryTypes = meta.Title, meta.Artist, meta.ArtistID, meta.Type, meta.SecondaryTypes
	d.Year = year(meta.ReleaseDate)
	d.Released, d.Disambiguation, d.Overview = meta.ReleaseDate, meta.Disambiguation, meta.Overview
	if meta.Genres != nil {
		d.Genres = meta.Genres
	}
	if meta.RatingVotes > 0 {
		d.Rating = &Rating{Value: meta.RatingValue, Votes: meta.RatingVotes}
	}
	d.Tracks = editionTrackList(meta.Editions, meta.Artist)
	c.markOwned(ctx, &d)
	return d, nil
}

// markOwned asks the library about the album and each of its tracks at once. A
// track is asked about under its own artist, which on a compilation is not the
// album's.
func (c *Catalog) markOwned(ctx context.Context, d *Detail) {
	if c.lib == nil {
		return
	}
	tracks := make([]soulsync.Named, len(d.Tracks.Tracks))
	for i, t := range d.Tracks.Tracks {
		artist := t.Artist
		if artist == "" {
			artist = d.Artist
		}
		tracks[i] = soulsync.Named{Name: t.Title, Artist: artist}
	}
	albumIn, tracksIn, err := c.lib.LibraryCheck(ctx, []soulsync.Named{{Name: d.Title, Artist: d.Artist}}, tracks)
	if err != nil {
		return
	}
	d.LibraryOK = true
	have := 0
	for i := range d.Tracks.Tracks {
		has := tracksIn[i]
		d.Tracks.Tracks[i].HasFile = &has
		if has {
			have++
		}
	}
	if len(tracks) > 0 {
		d.Library = &LibraryInfo{TracksHave: have, TracksTotal: len(tracks)}
	}
	// Complete only when every track is in the library: a match on the album's
	// name alone can be a few of its tracks, and then the rest can still be asked
	// for. Without a track list the album's own answer is all there is.
	if (len(tracks) > 0 && have == len(tracks)) || (len(tracks) == 0 && albumIn[0]) {
		d.Status = StatusAvailable
	}
}

// Ownership is how much of an album's track list is in the library. Total is 0
// when there is no track list; Complete then is the library's answer for the
// album as a whole.
type Ownership struct {
	Have     int  `json:"have"`
	Total    int  `json:"total"`
	Complete bool `json:"complete"`
}

const (
	// MaxOwned is the most albums one ownership question may name: a few pages
	// of results. More are left out, not guessed.
	MaxOwned   = 60
	ownedLooks = 8 // concurrent metadata lookups
)

// Owned says how much of each album is in the library, for the chips on search
// results and an artist's page: the albums' track lists from the metadata service
// (cached, in parallel), then every track of all of them in one question to the
// library. An album whose details cannot be read is left out; a library that
// cannot be asked is an empty answer and false.
func (c *Catalog) Owned(ctx context.Context, ids []string) (map[string]Ownership, bool) {
	out := map[string]Ownership{}
	if c.lib == nil {
		return out, false
	}
	var valid []string
	seen := map[string]bool{}
	for _, id := range ids {
		if musicbrainz.ValidID(id) && !seen[id] && len(valid) < MaxOwned {
			seen[id] = true
			valid = append(valid, id)
		}
	}
	if len(valid) == 0 {
		return out, true
	}

	metas := make([]*lidarrmeta.Album, len(valid))
	sem := make(chan struct{}, ownedLooks)
	var wg sync.WaitGroup
	for i, id := range valid {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if m, err := c.meta.Album(ctx, id); err == nil {
				metas[i] = &m
			}
		}()
	}
	wg.Wait()

	// One question for everything: each album by name, and every track of it.
	var albums, tracks []soulsync.Named
	type span struct{ album, from, to int }
	spans := make([]span, len(valid))
	for i, m := range metas {
		if m == nil {
			spans[i] = span{album: -1}
			continue
		}
		albums = append(albums, soulsync.Named{Name: m.Title, Artist: m.Artist})
		from := len(tracks)
		for _, t := range editionTrackList(m.Editions, m.Artist).Tracks {
			artist := t.Artist
			if artist == "" {
				artist = m.Artist
			}
			tracks = append(tracks, soulsync.Named{Name: t.Title, Artist: artist})
		}
		spans[i] = span{album: len(albums) - 1, from: from, to: len(tracks)}
	}
	if len(albums) == 0 {
		return out, true
	}
	albumIn, tracksIn, err := c.lib.LibraryCheck(ctx, albums, tracks)
	if err != nil {
		return map[string]Ownership{}, false
	}
	for i, s := range spans {
		if s.album < 0 {
			continue
		}
		o := Ownership{Total: s.to - s.from}
		for _, in := range tracksIn[s.from:s.to] {
			if in {
				o.Have++
			}
		}
		o.Complete = (o.Total > 0 && o.Have == o.Total) || (o.Total == 0 && albumIn[s.album])
		out[valid[i]] = o
	}
	return out, true
}

// RequestResult says what approving a request did.
type RequestResult string

const (
	// RequestAdded: it is in SoulSync and SoulSync was told to start on it.
	RequestAdded RequestResult = "added"
	// RequestAddedUnsearched: it is in SoulSync, but SoulSync was busy, so it
	// starts with SoulSync's next run.
	RequestAddedUnsearched RequestResult = "added_unsearched"
)

func editionTrackList(eds []lidarrmeta.Edition, albumArtist string) TrackList {
	pick, ok := lidarrmeta.PickEdition(eds)
	if !ok {
		return TrackList{Tracks: []Track{}}
	}
	tracks := make([]Track, 0, len(pick.Tracks))
	for _, t := range pick.Tracks {
		// Number by position: a vinyl or cassette edition's own numbering ("A1")
		// would look odd next to the CD-style lists everywhere else.
		number := t.Number
		if t.Position > 0 {
			number = strconv.Itoa(t.Position)
		}
		tr := Track{Disc: t.Disc, Number: number, Title: t.Title, DurationMs: t.DurationMs, Recording: t.Recording}
		if t.Artist != albumArtist {
			tr.Artist = t.Artist
		}
		tracks = append(tracks, tr)
	}
	return TrackList{
		Source: SourceEdition,
		Edition: &EditionInfo{
			ID: pick.ID, Date: pick.Date, Country: pick.Country, Label: pick.Label, Format: pick.Format,
			TrackCount: len(pick.Tracks), EditionsTotal: len(eds),
		},
		Tracks: tracks,
	}
}

// year pulls the year out of an ISO date ("1997", "1997-05-21").
func year(date string) int {
	if len(date) < 4 {
		return 0
	}
	n := 0
	for _, r := range date[:4] {
		if r < '0' || r > '9' {
			return 0
		}
		n = n*10 + int(r-'0')
	}
	return n
}

// ArtistHit is one artist in the results of a search.
type ArtistHit struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Disambiguation string `json:"disambiguation,omitempty"`
	Type           string `json:"type,omitempty"`
	Country        string `json:"country,omitempty"`
}

const (
	maxArtistHits  = 6
	minArtistScore = 50 // MusicBrainz scores 0-100; weaker matches are noise next to the album results
)

// SearchArtists finds the artists whose name matches term, best first. It only
// offers a way into their pages: nothing about the request flow changes.
func (c *Catalog) SearchArtists(ctx context.Context, term string) ([]ArtistHit, error) {
	hits, err := c.search.SearchArtists(ctx, term, maxArtistHits)
	if err != nil {
		return nil, err
	}
	out := make([]ArtistHit, 0, len(hits))
	for _, h := range hits {
		if h.Score < minArtistScore {
			continue
		}
		out = append(out, ArtistHit{ID: h.ID, Name: h.Name, Disambiguation: h.Disambiguation, Type: h.Type, Country: h.Country})
	}
	return out, nil
}

// ArtistPage is an artist and their release groups, the ones in the library marked.
type ArtistPage struct {
	ID             string  `json:"id"`
	Name           string  `json:"name"`
	Disambiguation string  `json:"disambiguation,omitempty"`
	Type           string  `json:"type,omitempty"`
	Albums         []Album `json:"albums"`
	LibraryOK      bool    `json:"libraryOk"`
	Photo          string  `json:"photo,omitempty"` // where to fetch the artist's picture, when there is one
}

// groupOf sorts a release group into one of the page's filters: studio albums,
// EPs, singles, and everything else (live albums, compilations, broadcasts, …).
func groupOf(primary string, secondary []string) string {
	switch {
	case primary == "Album" && len(secondary) == 0:
		return "albums"
	case primary == "EP":
		return "eps"
	case primary == "Single":
		return "singles"
	}
	return "more"
}

// Artist returns an artist's release groups, newest first, the ones in the
// library marked. A library that cannot be asked leaves the albums without a
// status (LibraryOK false), as in a search.
func (c *Catalog) Artist(ctx context.Context, id string) (ArtistPage, error) {
	if !musicbrainz.ValidID(id) {
		return ArtistPage{}, ErrInvalidID
	}
	a, err := c.meta.Artist(ctx, id)
	switch {
	case errors.Is(err, lidarrmeta.ErrNotFound):
		return ArtistPage{}, ErrNotInMetadata
	case err != nil:
		return ArtistPage{}, fmt.Errorf("%w: asking the metadata service: %v", ErrUnavailable, err)
	}
	page := ArtistPage{ID: a.ID, Name: a.Name, Disambiguation: a.Disambiguation, Type: a.Type, Albums: make([]Album, 0, len(a.Albums))}
	if c.photos != nil && a.PhotoURL() != "" {
		page.Photo = "/api/artist/" + id + "/photo"
	}
	for _, x := range a.Albums {
		page.Albums = append(page.Albums, Album{
			ID: x.ID, Title: x.Title, Artist: a.Name, ArtistID: a.ID, Type: x.Type, SecondaryTypes: x.SecondaryTypes,
			Year: year(x.ReleaseDate), Cover: "/api/cover/" + x.ID, Group: groupOf(x.Type, x.SecondaryTypes),
			releaseDate: x.ReleaseDate,
		})
	}
	sort.SliceStable(page.Albums, func(i, j int) bool {
		di, dj := page.Albums[i].releaseDate, page.Albums[j].releaseDate
		if (di == "") != (dj == "") {
			return di != ""
		}
		if di != dj {
			return di > dj
		}
		return page.Albums[i].Title < page.Albums[j].Title
	})
	page.LibraryOK = c.lib != nil // what is owned is asked by the page (Owned), as for a search
	return page, nil
}

// SetPhotos turns on artists' pictures.
func (c *Catalog) SetPhotos(p Photos) { c.photos = p }

// Photo sizes the page can ask for: a thumbnail for a search result, and the
// picture for the artist's page.
const (
	PhotoThumb = 96
	PhotoFull  = 480
)

// ArtistPhoto returns the artist's picture at the given size (PhotoThumb or
// PhotoFull), or coverart.ErrNoCover when there is none. It never takes an address from the caller: the metadata service's own
// answer says where the picture is, and the fetcher accepts only the image CDN.
func (c *Catalog) ArtistPhoto(ctx context.Context, id string, size int) ([]byte, string, error) {
	if !musicbrainz.ValidID(id) {
		return nil, "", ErrInvalidID
	}
	if size != PhotoThumb && size != PhotoFull {
		return nil, "", coverart.ErrInvalid
	}
	if c.photos == nil {
		return nil, "", coverart.ErrNoCover
	}
	a, err := c.meta.Artist(ctx, id)
	switch {
	case errors.Is(err, lidarrmeta.ErrNotFound):
		return nil, "", coverart.ErrNoCover
	case err != nil:
		return nil, "", fmt.Errorf("%w: asking the metadata service: %v", ErrUnavailable, err)
	}
	u := a.PhotoURL()
	if u == "" {
		return nil, "", coverart.ErrNoCover
	}
	return c.photos.Photo(ctx, id, u, size)
}
