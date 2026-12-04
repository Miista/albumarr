package requests

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/Miista/soulseerr/internal/auth"
	"github.com/Miista/soulseerr/internal/catalog"
	"github.com/Miista/soulseerr/internal/musicbrainz"
	"github.com/Miista/soulseerr/internal/soulsync"
)

// Playlists is SoulSync, which takes playlist requests: it reads a pasted link, and
// on approval saves the playlist and starts downloading what is missing.
type Playlists interface {
	Enabled() bool
	Resolve(ctx context.Context, source, link, id string) (soulsync.Playlist, error)
	Profiles(ctx context.Context) ([]soulsync.Profile, error)
	Add(ctx context.Context, p soulsync.Playlist, profile int64) (string, error)
	AddWish(ctx context.Context, profile int64, w soulsync.Wish) error
}

// Albums reads an album's details and track list, so a track request is built
// from what the catalog says, never from what a page sent.
type Albums interface {
	Detail(ctx context.Context, id string) (catalog.Detail, error)
}

// ErrBadTracks means a track request named no tracks, too many, or tracks the
// album does not have.
var ErrBadTracks = errors.New("requests: pick one or more of the album's tracks")

// maxPick is the most tracks one request may name: more than any album has.
const maxPick = 200

// ProfileLinks is who is linked to which SoulSync profile (the users table).
type ProfileLinks interface {
	SoulSyncProfile(sub string) (int64, bool)
	SetSoulSyncProfile(sub string, profile *int64) error
}

// NoProfileError means the requester is not linked to a SoulSync profile and none
// matches their name, so there is nobody to make the playlist for. The request
// stays pending until an admin links them.
type NoProfileError struct{ Name string }

func (e *NoProfileError) Error() string {
	return fmt.Sprintf("%s is not linked to a SoulSync profile: link them under Settings → Users, then approve again", e.Name)
}

// PlaylistAsk is a playlist as SoulSync read it, to be recorded.
type PlaylistAsk struct {
	Source string
	Key    string
	Link   string
	Name   string
	Owner  string
	Image  string
	Tracks int
}

func (p PlaylistAsk) key() string { return PlaylistPrefix + p.Source + ":" + p.Key }

// ErrBadInput means the request did not carry what a request needs.
var ErrBadInput = errors.New("requests: a request needs the album's and the artist's IDs, a title and an artist")

// Ask is what a request carries: the album and artist as the card showed them. The
// browser sends them; nothing here asks another service. Lidarr works out the real
// artist from the album, so a wrong artist ID cannot file an album under the wrong
// artist, and the title and artist are for the people reading the queue.
type Ask struct {
	AlbumID  string
	ArtistID string
	Title    string
	Artist   string
}

// EventKind is something that happened to a request, for whoever wants to tell
// people about it.
type EventKind string

const (
	// EventPending: a request was recorded and is waiting for an approver.
	EventPending EventKind = "pending"
	// EventAutoApproved: an approver's or admin's own request went straight through.
	EventAutoApproved EventKind = "auto_approved"
	// EventApproved: an approver approved it and Lidarr is searching for it.
	EventApproved EventKind = "approved"
	// EventDeclined: an approver declined it.
	EventDeclined EventKind = "declined"
	// EventFailed: it was approved and is in Lidarr, but the search could not be
	// started, so Lidarr will not look for it by itself. It stands for the approval too.
	EventFailed EventKind = "failed"
)

// Event is what happened, to which request, and who did it (for EventPending, the
// person who asked).
type Event struct {
	Kind   EventKind
	Record Record
	Actor  Person
	Result string // for approvals: what Lidarr did ("added", "added_unsearched")
}

// Observer is told what happens to requests. Observe is called with the flow's lock
// held, so it must return at once: queue the work, do not do it.
type Observer interface{ Observe(Event) }

// ErrForbidden means the person's role may not do that.
var ErrForbidden = errors.New("requests: not allowed")

// Result of asking for an album.
type Result string

const (
	// ResultPending: recorded, waiting for an approver. Nothing was sent to SoulSync.
	ResultPending Result = "pending"
	// ResultExists: SoulSync says the album is already in the library. Nothing
	// was recorded.
	ResultExists Result = "exists"
)

// Outcome is what Submit, Approve and Decline did.
type Outcome struct {
	// Result is ResultPending, ResultExists, or, once approved, what SoulSync was
	// told: "added" or "added_unsearched" (see catalog.RequestResult).
	Result string
	Record Record
}

// Service is the approval flow. Everything approved goes to SoulSync: an album or
// some of its tracks onto the requester's wishlist, a playlist as a mirror.
type Service struct {
	store *Store
	// mu serialises the flow. It is one process with a handful of users, and the
	// alternative, two approvers both calling Lidarr for one request, is worse than
	// a short wait. The database still enforces the rules; this keeps them tidy.
	mu sync.Mutex

	observer Observer
	pl       Playlists
	links    ProfileLinks
	albums   Albums
}

// SetAlbums lets people request some tracks of an album, which go to SoulSync
// (SetPlaylists) on the requester's wishlist. Without it, or without SoulSync,
// only whole albums can be requested.
func (s *Service) SetAlbums(a Albums) { s.albums = a }

// TracksEnabled reports whether tracks of an album can be requested.
func (s *Service) TracksEnabled() bool { return s.albums != nil && s.PlaylistsEnabled() }

// SubmitTracks is someone asking for some tracks of an album. The album is read
// from the catalog and the tracks looked up in its track list by recording, so
// only real tracks of a real album can be asked for, described as MusicBrainz
// describes them. Then it is the same flow as a playlist.
func (s *Service) SubmitTracks(ctx context.Context, p auth.Principal, albumID string, recordings []string) (Outcome, error) {
	if !p.Role.AtLeast(auth.User) || p.Role == auth.None {
		return Outcome{}, ErrForbidden
	}
	if !musicbrainz.ValidID(albumID) {
		return Outcome{}, catalog.ErrInvalidID
	}
	if !s.TracksEnabled() {
		return Outcome{}, catalog.ErrRequestsDisabled
	}
	if len(recordings) == 0 || len(recordings) > maxPick {
		return Outcome{}, ErrBadTracks
	}
	d, err := s.albums.Detail(ctx, albumID)
	if err != nil {
		return Outcome{}, err
	}
	if !d.MetadataOK {
		return Outcome{}, catalog.ErrNotInMetadata
	}
	w, err := wishFor(d, recordings)
	if err != nil {
		return Outcome{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, len(w.Tracks))
	for i, t := range w.Tracks {
		ids[i] = t.Recording
	}
	if rec, found, err := s.store.PendingFor(TracksKey(albumID, ids)); err != nil {
		return Outcome{}, err
	} else if found {
		if p.Role.AtLeast(auth.Approver) {
			return s.approveLocked(ctx, rec, p)
		}
		return Outcome{Result: string(ResultPending), Record: rec}, nil
	}
	rec, _, err := s.store.CreatePendingTracks(w, person(p))
	if err != nil {
		return Outcome{}, err
	}
	if p.Role.AtLeast(auth.Approver) {
		return s.approveLocked(ctx, rec, p)
	}
	s.emit(EventPending, rec, rec.Requester, "")
	return Outcome{Result: string(ResultPending), Record: rec}, nil
}

// wholeAlbum is every track of the album that can be asked for.
func (s *Service) wholeAlbum(ctx context.Context, albumID string) (soulsync.Wish, error) {
	d, err := s.albums.Detail(ctx, albumID)
	if err != nil {
		return soulsync.Wish{}, err
	}
	if !d.MetadataOK {
		return soulsync.Wish{}, catalog.ErrNotInMetadata
	}
	var all []string
	for _, t := range d.Tracks.Tracks {
		if t.Recording != "" {
			all = append(all, t.Recording)
		}
	}
	if len(all) == 0 {
		return soulsync.Wish{}, ErrBadTracks
	}
	return wishFor(d, all)
}

// wishFor is the album and the picked tracks, in album order, each once.
func wishFor(d catalog.Detail, recordings []string) (soulsync.Wish, error) {
	picked := map[string]bool{}
	for _, r := range recordings {
		if !musicbrainz.ValidID(r) {
			return soulsync.Wish{}, ErrBadTracks
		}
		picked[r] = true
	}
	w := soulsync.Wish{
		AlbumID: d.ID, Album: d.Title, AlbumArtist: d.Artist, Type: d.Type,
		SecondaryTypes: d.SecondaryTypes, Date: d.Released, TrackTotal: len(d.Tracks.Tracks),
	}
	if e := d.Tracks.Edition; e != nil {
		w.ReleaseID = e.ID
		// The album's own date, as its tags would have it. An edition's is often
		// only a year (stored as 1 January) or a later reissue's.
		if w.Date == "" {
			w.Date = e.Date
		}
	}
	found := map[string]bool{}
	for i, t := range d.Tracks.Tracks {
		if t.Recording == "" || !picked[t.Recording] || found[t.Recording] {
			continue
		}
		found[t.Recording] = true
		n, err := strconv.Atoi(t.Number)
		if err != nil {
			n = i + 1
		}
		w.Tracks = append(w.Tracks, soulsync.WishTrack{
			Recording: t.Recording, Title: t.Title, Artist: t.Artist, Disc: max(t.Disc, 1), Number: n, DurationMs: t.DurationMs,
		})
	}
	if len(found) != len(picked) {
		return soulsync.Wish{}, ErrBadTracks // a track this album does not have
	}
	return w, nil
}

// SetPlaylists lets people request playlists, which go to SoulSync, each made in
// the requester's SoulSync profile as links records it. Nil, or a SoulSync that is
// not configured, turns playlist requests off.
func (s *Service) SetPlaylists(p Playlists, links ProfileLinks) { s.pl, s.links = p, links }

// profileFor is the SoulSync profile a request's playlist is made in: the one an
// admin linked the requester to, or else the one profile whose name is the
// requester's (ignoring case), which is then linked so it is not guessed again.
// SoulSync cannot be asked which profile belongs to an identity-provider account,
// and two people never share a name in a household, so the name is a safe first
// guess; an admin can change the link at any time.
func (s *Service) profileFor(ctx context.Context, who Person) (int64, error) {
	if s.links != nil {
		if id, ok := s.links.SoulSyncProfile(who.Sub); ok {
			return id, nil
		}
	}
	profiles, err := s.pl.Profiles(ctx)
	if err != nil {
		return 0, err
	}
	id, ok := MatchProfile(profiles, who.Name)
	if !ok {
		return 0, &NoProfileError{Name: who.Name}
	}
	if s.links != nil {
		// A failed write only means the name is matched again next time.
		_ = s.links.SetSoulSyncProfile(who.Sub, &id)
	}
	return id, nil
}

// MatchProfile is the one profile named name, ignoring case and surrounding
// spaces. No match, or more than one, is no answer.
func MatchProfile(profiles []soulsync.Profile, name string) (int64, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return 0, false
	}
	var found int64
	for _, p := range profiles {
		if strings.EqualFold(strings.TrimSpace(p.Name), name) {
			if found != 0 {
				return 0, false
			}
			found = p.ID
		}
	}
	return found, found != 0
}

// PlaylistsEnabled reports whether playlists can be requested.
func (s *Service) PlaylistsEnabled() bool { return s.pl != nil && s.pl.Enabled() }

// ResolvePlaylist reads a pasted link through SoulSync, for the page to show
// before anyone asks for it.
func (s *Service) ResolvePlaylist(ctx context.Context, p auth.Principal, source, link, id string) (soulsync.Playlist, error) {
	if !p.Role.AtLeast(auth.User) || p.Role == auth.None {
		return soulsync.Playlist{}, ErrForbidden
	}
	if !s.PlaylistsEnabled() {
		return soulsync.Playlist{}, catalog.ErrRequestsDisabled
	}
	if !soulsync.ValidSource(source) {
		return soulsync.Playlist{}, soulsync.ErrBadLink
	}
	return s.pl.Resolve(ctx, source, link, id)
}

// SoulSyncProfiles lists the SoulSync profiles a person can be linked to.
func (s *Service) SoulSyncProfiles(ctx context.Context) ([]soulsync.Profile, error) {
	if !s.PlaylistsEnabled() {
		return nil, catalog.ErrRequestsDisabled
	}
	return s.pl.Profiles(ctx)
}

// PendingPlaylist is the pending request for a playlist SoulSync read, if any.
func (s *Service) PendingPlaylist(pl soulsync.Playlist) (Record, bool, error) {
	return s.store.PendingFor(PlaylistAsk{Source: pl.Source, Key: pl.Key}.key())
}

// SubmitPlaylist is someone asking for a playlist: the link is read again (the page
// only sends what it pasted), then it is the same flow as an album. A plain user's
// request waits for an approver, an approver's or admin's goes straight to SoulSync,
// and a second ask for a playlist that is waiting is not a second request.
func (s *Service) SubmitPlaylist(ctx context.Context, p auth.Principal, source, link, id string) (Outcome, error) {
	pl, err := s.ResolvePlaylist(ctx, p, source, link, id)
	if err != nil {
		return Outcome{}, err
	}
	ask := PlaylistAsk{Source: pl.Source, Key: pl.Key, Link: pl.URL, Name: pl.Name, Owner: pl.Owner, Image: pl.Image, Tracks: len(pl.Tracks)}
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec, found, err := s.store.PendingFor(ask.key()); err != nil {
		return Outcome{}, err
	} else if found {
		if p.Role.AtLeast(auth.Approver) {
			return s.approveLocked(ctx, rec, p)
		}
		return Outcome{Result: string(ResultPending), Record: rec}, nil
	}
	rec, _, err := s.store.CreatePendingPlaylist(ask, person(p))
	if err != nil {
		return Outcome{}, err
	}
	if p.Role.AtLeast(auth.Approver) {
		return s.approveLocked(ctx, rec, p)
	}
	s.emit(EventPending, rec, rec.Requester, "")
	return Outcome{Result: string(ResultPending), Record: rec}, nil
}

// SetObserver makes o hear about what happens to requests. Nil stops it.
func (s *Service) SetObserver(o Observer) { s.observer = o }

func (s *Service) emit(kind EventKind, rec Record, actor Person, result string) {
	if s.observer != nil {
		s.observer.Observe(Event{Kind: kind, Record: rec, Actor: actor, Result: result})
	}
}

// NewService returns the flow over a store. Nothing can be requested until it is
// given SoulSync (SetPlaylists) and, for albums and tracks, the catalog (SetAlbums).
func NewService(store *Store) *Service { return &Service{store: store} }

// Store exposes the records.
func (s *Service) Store() *Store { return s.store }

// Pending returns the pending requests among the albums, by album ID.
func (s *Service) Pending(albumIDs []string) (map[string]Record, error) {
	return s.store.Pending(albumIDs)
}

// Delete removes a request record, and only the record: whatever Lidarr did for it
// stays. An admin may delete any request; anyone else only their own that is still
// pending, which is how a person takes back a request nobody has looked at.
func (s *Service) Delete(_ context.Context, by auth.Principal, id int64) (Record, error) {
	if by.Role == auth.None || !by.Role.AtLeast(auth.User) {
		return Record{}, ErrForbidden
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.store.Get(id)
	if err != nil {
		return Record{}, err
	}
	if by.Role != auth.Admin && !(rec.State == Pending && rec.Requester.Sub == by.Sub) {
		return Record{}, ErrForbidden
	}
	if err := s.store.Delete(id); err != nil {
		return Record{}, err
	}
	return rec, nil
}

// LastApproved is the album's most recently approved request, if any. Approved
// records do not block a new request, so this is how the sheet can say that the
// album was approved before and Lidarr no longer wants it.
func (s *Service) LastApproved(albumID string) (Record, bool, error) {
	return s.store.LastApproved(albumID)
}

func person(p auth.Principal) Person { return Person{Sub: p.Sub, Name: p.Name} }

// Submit is someone asking for a whole album: every track of it, onto their own
// SoulSync wishlist once approved. SoulSync downloads tracks that share an album
// as one album.
//
// A plain user's request is recorded as pending and goes no further. An
// approver's or admin's is approved at once, since they could approve it
// themselves a second later; their own approval is marked automatic. If SoulSync
// says the album is already in the library nothing is recorded. A request for an
// album with a pending request is not a second one: a user is told it is
// pending, an approver's click approves the existing one.
//
// The album and its tracks are read from the catalog; only the album's ID is
// taken from the page.
func (s *Service) Submit(ctx context.Context, p auth.Principal, a Ask) (Outcome, error) {
	if !musicbrainz.ValidID(a.AlbumID) {
		return Outcome{}, catalog.ErrInvalidID
	}
	if !p.Role.AtLeast(auth.User) || p.Role == auth.None {
		return Outcome{}, ErrForbidden
	}
	if !s.TracksEnabled() {
		return Outcome{}, catalog.ErrRequestsDisabled
	}
	d, err := s.albums.Detail(ctx, a.AlbumID)
	if err != nil {
		return Outcome{}, err
	}
	if !d.MetadataOK {
		return Outcome{}, catalog.ErrNotInMetadata
	}
	var all []string
	for _, t := range d.Tracks.Tracks {
		if t.Recording != "" {
			all = append(all, t.Recording)
		}
	}
	if len(all) == 0 {
		return Outcome{}, ErrBadTracks // no track list to ask for
	}
	w, err := wishFor(d, all)
	if err != nil {
		return Outcome{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if rec, found, err := s.store.PendingFor(a.AlbumID); err != nil {
		return Outcome{}, err
	} else if found {
		if p.Role.AtLeast(auth.Approver) {
			return s.approveLocked(ctx, rec, p)
		}
		return Outcome{Result: string(ResultPending), Record: rec}, nil
	}
	if d.Status == catalog.StatusAvailable {
		return Outcome{Result: string(ResultExists)}, nil
	}

	rec, _, err := s.store.CreatePendingAlbum(w, d.ArtistID, person(p))
	if err != nil {
		return Outcome{}, err
	}
	if p.Role.AtLeast(auth.Approver) {
		return s.approveLocked(ctx, rec, p)
	}
	s.emit(EventPending, rec, rec.Requester, "")
	return Outcome{Result: string(ResultPending), Record: rec}, nil
}

// Approve approves a pending request: it goes to SoulSync, onto the requester's
// wishlist or as their playlist. If SoulSync cannot take it now the request
// stays pending, so the approver can try again, and the error says why.
func (s *Service) Approve(ctx context.Context, by auth.Principal, id int64) (Outcome, error) {
	if !by.Role.AtLeast(auth.Approver) {
		return Outcome{}, ErrForbidden
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.store.Get(id)
	if err != nil {
		return Outcome{}, err
	}
	if rec.State != Pending {
		return Outcome{}, ErrNotPending
	}
	enabled := s.TracksEnabled()
	if rec.Kind == KindPlaylist {
		enabled = s.PlaylistsEnabled()
	}
	if !enabled {
		return Outcome{}, catalog.ErrRequestsDisabled
	}
	return s.approveLocked(ctx, rec, by)
}

// fulfil hands an approved request to SoulSync: an album or some of its tracks
// onto the requester's wishlist, a playlist read again from its link so the
// tracks are today's. One that SoulSync took but could not start on yet is
// added_unsearched: it starts with SoulSync's next run.
func (s *Service) fulfil(ctx context.Context, rec Record) (catalog.RequestResult, string, error) {
	if rec.Kind != KindPlaylist {
		if rec.Wish == nil && rec.Kind == KindAlbum && s.albums != nil {
			// An album request from before albums went to SoulSync carries no
			// track list: read it now.
			if w, err := s.wholeAlbum(ctx, rec.AlbumID); err == nil {
				rec.Wish = &w
			}
		}
		return s.fulfilTracks(ctx, rec)
	}
	// Whose it is comes first: without a profile nothing should reach SoulSync.
	profile, err := s.profileFor(ctx, rec.Requester)
	if err != nil {
		return "", "", err
	}
	key := strings.TrimPrefix(rec.AlbumID, PlaylistPrefix+rec.Source+":")
	pl, err := s.pl.Resolve(ctx, rec.Source, rec.Link, key)
	if err != nil {
		return "", "", err
	}
	target, err := s.pl.Add(ctx, pl, profile)
	switch {
	case errors.Is(err, soulsync.ErrBusy) && target != "":
		return catalog.RequestAddedUnsearched, target, nil
	case err != nil:
		return "", "", err
	}
	return catalog.RequestAdded, target, nil
}

// fulfilTracks puts the tracks on the requester's wishlist and starts a run. The
// target is the profile, which is where the arrival check looks.
func (s *Service) fulfilTracks(ctx context.Context, rec Record) (catalog.RequestResult, string, error) {
	if rec.Wish == nil || len(rec.Wish.Tracks) == 0 {
		return "", "", ErrBadTracks
	}
	profile, err := s.profileFor(ctx, rec.Requester)
	if err != nil {
		return "", "", err
	}
	target := strconv.FormatInt(profile, 10)
	switch err := s.pl.AddWish(ctx, profile, *rec.Wish); {
	case errors.Is(err, soulsync.ErrBusy):
		return catalog.RequestAddedUnsearched, target, nil
	case err != nil:
		return "", "", err
	}
	return catalog.RequestAdded, target, nil
}

func (s *Service) approveLocked(ctx context.Context, rec Record, by auth.Principal) (Outcome, error) {
	res, target, err := s.fulfil(ctx, rec)
	if err != nil {
		return Outcome{}, err // still pending
	}
	done, err := s.store.ApproveTo(rec.ID, person(by), string(res), rec.Requester.Sub == by.Sub, target)
	if err != nil {
		return Outcome{}, err
	}
	switch {
	case res == catalog.RequestAddedUnsearched:
		s.emit(EventFailed, done, person(by), string(res)) // it stands for the approval too
	case done.AutoApproved:
		s.emit(EventAutoApproved, done, person(by), string(res))
	default:
		s.emit(EventApproved, done, person(by), string(res))
	}
	return Outcome{Result: string(res), Record: done}, nil
}

// Decline declines a pending request, with a reason shown to the requester.
// Lidarr is not involved. The album can be requested again.
func (s *Service) Decline(_ context.Context, by auth.Principal, id int64, reason string) (Outcome, error) {
	if !by.Role.AtLeast(auth.Approver) {
		return Outcome{}, ErrForbidden
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.store.Decline(id, person(by), reason)
	if err != nil {
		return Outcome{}, err
	}
	s.emit(EventDeclined, rec, person(by), "")
	return Outcome{Result: string(Declined), Record: rec}, nil
}

// Scope of a list: whose requests.
type Scope string

const (
	ScopeMine    Scope = "mine"    // the requester's own: any user
	ScopePending Scope = "pending" // the queue: approvers
	ScopeAll     Scope = "all"     // everything, with history: admins
)

// List returns requests in a scope. What a role may see is decided here, not by
// whoever calls: a user sees their own and nothing else.
func (s *Service) List(p auth.Principal, scope Scope) ([]Record, error) {
	switch scope {
	case ScopeMine:
		if !p.Role.AtLeast(auth.User) || p.Role == auth.None {
			return nil, ErrForbidden
		}
		return s.store.List(Filter{RequesterSub: p.Sub})
	case ScopePending:
		if !p.Role.AtLeast(auth.Approver) {
			return nil, ErrForbidden
		}
		return s.store.List(Filter{State: Pending})
	case ScopeAll:
		if !p.Role.AtLeast(auth.Admin) {
			return nil, ErrForbidden
		}
		return s.store.List(Filter{})
	}
	return nil, fmt.Errorf("requests: unknown scope %q", scope)
}
