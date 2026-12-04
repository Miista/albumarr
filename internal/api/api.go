// Package api implements albumarr's HTTP handlers: album search, one album's
// detail, requesting, settings, users, the cover-art proxy, and a health probe.
// Signing in is authy's, wrapped around the whole server in main.go; what a
// signed-in person may do is decided here, per route, from their role (see
// internal/auth).
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog"

	"github.com/Miista/albumarr/internal/auth"
	"github.com/Miista/albumarr/internal/catalog"
	"github.com/Miista/albumarr/internal/coverart"
	"github.com/Miista/albumarr/internal/httplog"
	"github.com/Miista/albumarr/internal/issues"
	"github.com/Miista/albumarr/internal/lidarr"
	"github.com/Miista/albumarr/internal/notify"
	"github.com/Miista/albumarr/internal/requests"
	"github.com/Miista/albumarr/internal/settings"
	"github.com/Miista/albumarr/internal/soulsync"
	"github.com/Miista/albumarr/internal/users"
)

const (
	minQueryLen = 2
	maxQueryLen = 100
)

// Catalog is the part of the catalog the handlers use.
type Catalog interface {
	Search(ctx context.Context, term string, offset int) (catalog.SearchResult, error)
	Detail(ctx context.Context, id string) (catalog.Detail, error)
}

// Requests is the approval flow: asking, deciding, listing, and what is waiting.
type Requests interface {
	Submit(ctx context.Context, p auth.Principal, a requests.Ask) (requests.Outcome, error)
	Approve(ctx context.Context, by auth.Principal, id int64) (requests.Outcome, error)
	Decline(ctx context.Context, by auth.Principal, id int64, reason string) (requests.Outcome, error)
	List(p auth.Principal, scope requests.Scope) ([]requests.Record, error)
	Delete(ctx context.Context, by auth.Principal, id int64) (requests.Record, error)
	Pending(albumIDs []string) (map[string]requests.Record, error)
	LastApproved(albumID string) (requests.Record, bool, error)
}

// CoverFetcher fetches an album's front cover at 250 or 500 pixels.
type CoverFetcher interface {
	Front(ctx context.Context, id string, size int) (data []byte, contentType string, err error)
}

// Settings is the part of the settings service the handlers use.
type Settings interface {
	View() settings.View
	Patch(ctx context.Context, p settings.Patch) (settings.PatchResult, error)
	Test(ctx context.Context, url, key string) (settings.TestResult, error)
}

// Authenticator says who a request is from and what they may do.
type Authenticator interface {
	Principal(r *http.Request) (auth.Principal, bool)
}

// Users is the list of people who have signed in, and who is an approver.
type Users interface {
	List() ([]users.User, error)
	SetApprover(sub string, approver bool) error
	SetSoulSyncProfile(sub string, profile *int64) error
}

// Issues is what is wrong, as the Issues page shows it. Fresh runs the checks
// again; Issues may answer from a recent run.
type Issues interface {
	Issues(ctx context.Context) []issues.Issue
	Fresh(ctx context.Context) []issues.Issue
}

// NotifyAdmin is the admin's side of notifications: the ntfy server and which events
// the shared channel is sent.
type NotifyAdmin interface {
	View() notify.View
	Patch(ctx context.Context, p notify.Patch) (notify.View, error)
	Test(ctx context.Context, in notify.TestInput) (notify.TestResult, error)
}

// NotifyUser is each person's side: their own topic and which events go to it.
type NotifyUser interface {
	View(sub string) (notify.UserView, error)
	Save(sub, topic string, types []string) (notify.UserView, error)
	Test(ctx context.Context, sub string) (notify.TestResult, error)
}

// Artists finds artists and lists an artist's albums. It is a way to browse: the
// request flow is the same whether an album was found by name or on an artist's page.
type Artists interface {
	SearchArtists(ctx context.Context, term string) ([]catalog.ArtistHit, error)
	Artist(ctx context.Context, id string) (catalog.ArtistPage, error)
	ArtistPhoto(ctx context.Context, id string, size int) (data []byte, contentType string, err error)
}

// Playlists is requesting a playlist by its link, handed to SoulSync on approval.
type Playlists interface {
	PlaylistsEnabled() bool
	ResolvePlaylist(ctx context.Context, p auth.Principal, source, link, id string) (soulsync.Playlist, error)
	PendingPlaylist(pl soulsync.Playlist) (requests.Record, bool, error)
	SubmitPlaylist(ctx context.Context, p auth.Principal, source, link, id string) (requests.Outcome, error)
	// SoulSyncProfiles lists the profiles a person can be linked to.
	SoulSyncProfiles(ctx context.Context) ([]soulsync.Profile, error)
	// TracksEnabled and SubmitTracks: some tracks of an album, to the
	// requester's SoulSync wishlist.
	TracksEnabled() bool
	SubmitTracks(ctx context.Context, p auth.Principal, albumID string, recordings []string) (requests.Outcome, error)
}

// Progress says where albums stand in Lidarr, to show on the requests lists.
type Progress interface {
	Progress(ctx context.Context, ids []string) map[string]catalog.Progress
}

// Server holds the handlers' dependencies.
type Server struct {
	catalog  Catalog
	covers   CoverFetcher
	settings Settings
	auth     Authenticator
	users    Users
	requests Requests
	issues   Issues
	notifyA  NotifyAdmin
	notifyU  NotifyUser
	progress Progress
	artists  Artists
	lists    Playlists
	log      zerolog.Logger
}

// Playlists lets people paste a playlist link and request it. Without it those
// routes answer 404, as if they were not there.
func (s *Server) Playlists(p Playlists) *Server {
	s.lists = p
	return s
}

// Artists lets people search for an artist and open their page. Without it those
// routes answer 404, as if they were not there.
func (s *Server) Artists(a Artists) *Server {
	s.artists = a
	return s
}

// Progress lets the requests lists show how each approved album is doing in
// Lidarr. Without it they simply show the request's own state.
func (s *Server) Progress(p Progress) *Server {
	s.progress = p
	return s
}

// Notifications gives the server the notification settings. Without them the
// notification routes answer 404, as if they were not there.
func (s *Server) Notifications(a NotifyAdmin, u NotifyUser) *Server {
	s.notifyA, s.notifyU = a, u
	return s
}

// New returns a Server.
func New(c Catalog, covers CoverFetcher, st Settings, a Authenticator, u Users, rq Requests, is Issues, log zerolog.Logger) *Server {
	return &Server{catalog: c, covers: covers, settings: st, auth: a, users: u, requests: rq, issues: is, log: log}
}

type principalKey struct{}

// guard runs h only for someone signed in who may do what min may. Nobody signed
// in is 401, so the page knows to sign in; signed in but not allowed is 403. The
// check is here, in the handler's path, and not in the page: a hidden button is
// not access control.
func (s *Server) guard(min auth.Role, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok := s.auth.Principal(r)
		switch {
		case !ok:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		case !p.Role.AtLeast(min) || p.Role == auth.None:
			http.Error(w, "You do not have access to this", http.StatusForbidden)
			return
		}
		httplog.SetUser(r.Context(), p.Sub) // for the access log
		h(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
	}
}

// who is the signed-in person behind a guarded request, for the log.
func who(r *http.Request) auth.Principal {
	p, _ := r.Context().Value(principalKey{}).(auth.Principal)
	return p
}

// Routes registers the API on mux.
func (s *Server) Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/me", s.handleMe)
	mux.HandleFunc("GET /api/search", s.guard(auth.User, s.handleSearch))
	mux.HandleFunc("GET /api/album/{id}", s.guard(auth.User, s.handleAlbum))
	// Any user may ask. What happens next depends on who: a user's request waits
	// for an approver, an approver's or admin's goes straight to Lidarr (which
	// spends indexer queries and starts a download). The service decides, not this
	// route, so the rule is in one place and tested there.
	mux.HandleFunc("POST /api/album/{id}/request", s.guard(auth.User, s.handleRequest))
	mux.HandleFunc("POST /api/album/{id}/tracks/request", s.guard(auth.User, s.handleTracksRequest))
	mux.HandleFunc("GET /api/requests", s.guard(auth.User, s.handleListRequests))
	// A pasted playlist link: read it (through SoulSync), then ask for it. The same
	// approval flow as albums decides what happens next.
	mux.HandleFunc("POST /api/playlist/preview", s.guard(auth.User, s.handlePlaylistPreview))
	mux.HandleFunc("POST /api/playlist/request", s.guard(auth.User, s.handlePlaylistRequest))
	mux.HandleFunc("POST /api/requests/{id}/approve", s.guard(auth.Approver, s.handleApprove))
	mux.HandleFunc("POST /api/requests/{id}/decline", s.guard(auth.Approver, s.handleDecline))
	mux.HandleFunc("GET /api/artists", s.guard(auth.User, s.handleArtistSearch))
	mux.HandleFunc("GET /api/artist/{id}", s.guard(auth.User, s.handleArtist))
	mux.HandleFunc("GET /api/artist/{id}/photo", s.guard(auth.User, s.handleArtistPhoto))
	mux.HandleFunc("DELETE /api/requests/{id}", s.guard(auth.User, s.handleDeleteRequest))
	mux.HandleFunc("GET /api/cover/{id}", s.guard(auth.User, s.handleCover))
	mux.HandleFunc("GET /api/settings", s.guard(auth.Admin, s.handleSettings))
	mux.HandleFunc("POST /api/settings", s.guard(auth.Admin, s.handleSaveSettings))
	mux.HandleFunc("POST /api/settings/test", s.guard(auth.Admin, s.handleTestSettings))
	mux.HandleFunc("GET /api/issues", s.guard(auth.Admin, s.handleIssues))
	mux.HandleFunc("GET /api/notifications", s.guard(auth.Admin, s.handleNotifications))
	mux.HandleFunc("POST /api/notifications", s.guard(auth.Admin, s.handleSaveNotifications))
	mux.HandleFunc("POST /api/notifications/test", s.guard(auth.Admin, s.handleTestNotifications))
	mux.HandleFunc("GET /api/me/notifications", s.guard(auth.User, s.handleMyNotifications))
	mux.HandleFunc("POST /api/me/notifications", s.guard(auth.User, s.handleSaveMyNotifications))
	mux.HandleFunc("POST /api/me/notifications/test", s.guard(auth.User, s.handleTestMyNotifications))
	mux.HandleFunc("GET /api/users", s.guard(auth.Admin, s.handleUsers))
	mux.HandleFunc("POST /api/users/approver", s.guard(auth.Admin, s.handleSetApprover))
	mux.HandleFunc("POST /api/users/soulsync-profile", s.guard(auth.Admin, s.handleSetSoulSyncProfile))
	mux.HandleFunc("GET /api/soulsync/profiles", s.guard(auth.Admin, s.handleSoulSyncProfiles))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "ok")
	})
}

// handleMe tells the page who is signed in and what to show. It is open to anyone
// signed in, including someone who has no access, so the page can say so instead
// of failing every call; it says nothing about Lidarr beyond what a user sees anyway.
func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	p, ok := s.auth.Principal(r)
	if !ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
		return
	}
	me := map[string]any{"sub": p.Sub, "name": p.Name, "email": p.Email, "role": p.Role.String(), "local": p.Local}
	if p.Role.AtLeast(auth.User) {
		v := s.settings.View()
		me["lidarr_configured"] = v.Configured
		me["requests_enabled"] = v.RequestsEnabled
		me["playlists_enabled"] = s.lists != nil && s.lists.PlaylistsEnabled()
		if p.Role == auth.Admin && v.Values.WebURL != "" {
			me["lidarr_web_url"] = v.Values.WebURL // only admins are shown Lidarr at all
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, me)
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if n := utf8.RuneCountInString(q); n < minQueryLen || n > maxQueryLen {
		http.Error(w, fmt.Sprintf("q must be %d-%d characters", minQueryLen, maxQueryLen), http.StatusBadRequest)
		return
	}

	offset := 0
	if v := r.URL.Query().Get("offset"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > catalog.MaxOffset {
			http.Error(w, fmt.Sprintf("offset must be a whole number from 0 to %d", catalog.MaxOffset), http.StatusBadRequest)
			return
		}
		offset = n
	}

	res, err := s.catalog.Search(r.Context(), q, offset)
	if err != nil {
		if r.Context().Err() == nil {
			s.log.Error().Err(err).Msg(fmt.Sprintf("search for %q failed", q))
		}
		http.Error(w, "Search is busy right now. Try again in a moment.", http.StatusBadGateway)
		return
	}

	s.markPending(res.Albums)
	writeJSON(w, map[string]any{"query": q, "offset": offset, "albums": res.Albums, "libraryOk": res.LibraryOK, "hasMore": res.HasMore})
}

// markPending shows a waiting request on the albums that have one. Lidarr's own
// state wins: an album it already knows keeps its chip. A failure to read the
// records only costs the chip; it must not break a search.
func (s *Server) handleArtistSearch(w http.ResponseWriter, r *http.Request) {
	if s.artists == nil {
		http.NotFound(w, r)
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if n := utf8.RuneCountInString(q); n < minQueryLen || n > maxQueryLen {
		http.Error(w, fmt.Sprintf("q must be %d-%d characters", minQueryLen, maxQueryLen), http.StatusBadRequest)
		return
	}
	hits, err := s.artists.SearchArtists(r.Context(), q)
	if err != nil {
		if r.Context().Err() == nil {
			s.log.Error().Err(err).Msg(fmt.Sprintf("artist search for %q failed", q))
		}
		http.Error(w, "Search is busy right now. Try again in a moment.", http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]any{"query": q, "artists": hits})
}

func (s *Server) handleArtistPhoto(w http.ResponseWriter, r *http.Request) {
	if s.artists == nil {
		http.NotFound(w, r)
		return
	}
	size := catalog.PhotoFull
	switch r.URL.Query().Get("size") {
	case "", "480":
	case "96":
		size = catalog.PhotoThumb
	default:
		http.Error(w, "size must be 96 or 480", http.StatusBadRequest)
		return
	}
	data, contentType, err := s.artists.ArtistPhoto(r.Context(), r.PathValue("id"), size)
	switch {
	case errors.Is(err, catalog.ErrInvalidID), errors.Is(err, coverart.ErrInvalid):
		http.Error(w, "invalid artist id", http.StatusBadRequest)
		return
	case errors.Is(err, coverart.ErrNoCover):
		w.Header().Set("Cache-Control", "public, max-age=3600")
		http.Error(w, "no photo", http.StatusNotFound)
		return
	case err != nil:
		if r.Context().Err() == nil {
			s.log.Warn().Err(err).Msg("artist photo failed")
		}
		http.Error(w, "photo unavailable", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(data)
}

func (s *Server) handleArtist(w http.ResponseWriter, r *http.Request) {
	if s.artists == nil {
		http.NotFound(w, r)
		return
	}
	page, err := s.artists.Artist(r.Context(), r.PathValue("id"))
	switch {
	case errors.Is(err, catalog.ErrInvalidID):
		http.Error(w, "invalid artist id", http.StatusBadRequest)
		return
	case errors.Is(err, catalog.ErrNotInMetadata):
		http.Error(w, "No such artist", http.StatusNotFound)
		return
	case err != nil:
		s.log.Warn().Err(err).Msg("artist page failed")
		http.Error(w, "The artist is unavailable", http.StatusBadGateway)
		return
	}
	s.markPending(page.Albums)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, page)
}

func (s *Server) markPending(albums []catalog.Album) {
	ids := make([]string, len(albums))
	for i, a := range albums {
		ids[i] = a.ID
	}
	pending, err := s.requests.Pending(ids)
	if err != nil {
		s.log.Warn().Err(err).Msg("could not read pending requests for the search results")
		return
	}
	for i := range albums {
		if _, ok := pending[albums[i].ID]; ok && albums[i].Status == "" {
			albums[i].Status = catalog.StatusPending
		}
	}
}

// albumDetail is the album sheet: the catalog's detail, and for approvers the
// request that is waiting, so they can decide from the sheet.
type albumDetail struct {
	catalog.Detail
	PendingRequest *requests.Record `json:"pendingRequest,omitempty"`
	// EarlierApproval is set when the album can be requested although a request for
	// it was approved before: Lidarr has since dropped it (unmonitored or removed it).
	EarlierApproval *earlierApproval `json:"earlierApproval,omitempty"`
	// CanPickTracks: some tracks of this album can be requested on their own
	// (SoulSync is configured and the track list names its recordings).
	CanPickTracks bool `json:"canPickTracks"`
}

// earlierApproval says an approval exists, and whether it was the viewer's own. It
// names no one else.
type earlierApproval struct {
	At    time.Time `json:"at"`
	ByYou bool      `json:"byYou"`
}

func (s *Server) handleAlbum(w http.ResponseWriter, r *http.Request) {
	d, err := s.catalog.Detail(r.Context(), r.PathValue("id"))
	if errors.Is(err, catalog.ErrInvalidID) {
		http.Error(w, "invalid album id", http.StatusBadRequest)
		return
	}
	if err != nil {
		s.log.Error().Err(err).Msg("album detail failed")
		http.Error(w, "Album details are unavailable", http.StatusBadGateway)
		return
	}
	out := albumDetail{Detail: d}
	if s.lists != nil && s.lists.TracksEnabled() && d.MetadataOK {
		for _, t := range d.Tracks.Tracks {
			if t.Recording != "" {
				out.CanPickTracks = true
				break
			}
		}
	}
	if id := r.PathValue("id"); d.Status == "" {
		pending, err := s.requests.Pending([]string{id})
		if err != nil {
			s.log.Warn().Err(err).Msg("could not read the pending request for an album")
		} else if rec, ok := pending[id]; ok {
			out.Status, out.CanRequest = catalog.StatusPending, false
			if p, _ := s.auth.Principal(r); p.Role.AtLeast(auth.Approver) {
				out.PendingRequest = &rec
			}
		}
	}
	if d.CanRequest {
		if rec, ok, err := s.requests.LastApproved(r.PathValue("id")); err != nil {
			s.log.Warn().Err(err).Msg("could not read an album's earlier approval")
		} else if ok {
			p, _ := s.auth.Principal(r)
			at := rec.CreatedAt
			if rec.DecidedAt != nil {
				at = *rec.DecidedAt
			}
			out.EarlierApproval = &earlierApproval{At: at, ByYou: rec.Requester.Sub == p.Sub}
		}
	}
	writeJSON(w, out)
}

// writeGuard refuses a write that a browser sent on behalf of another site.
// albumarr has no login, so anything that can reach the port can write; what
// this prevents is a web page you merely visit making your browser do it. A
// custom header cannot be sent cross-origin without a CORS preflight, which
// this server never grants, and Sec-Fetch-Site says outright where a modern
// browser's request came from.
func writeGuard(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("X-Albumarr") != "1" {
		http.Error(w, "missing X-Albumarr header", http.StatusForbidden)
		return false
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return false
	}
	return true
}

func (s *Server) handleRequest(w http.ResponseWriter, r *http.Request) {
	if !writeGuard(w, r) {
		return
	}
	id, p := r.PathValue("id"), who(r)
	// What the card carried: the artist's ID and the names for the queue. Lidarr
	// works out the real artist from the album, so none of it can file an album under
	// the wrong artist; it is only validated for shape (see requests.Service.Submit).
	var body struct {
		ArtistID string `json:"artistId"`
		Title    string `json:"title"`
		Artist   string `json:"artist"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	out, err := s.requests.Submit(r.Context(), p, requests.Ask{AlbumID: id, ArtistID: body.ArtistID, Title: body.Title, Artist: body.Artist})
	if err != nil {
		s.requestFailed(w, r, err, "request for album "+id)
		return
	}
	s.log.Info().Str("by", p.Sub).Msg(fmt.Sprintf("%s requested album %s: %s", p.Username, id, out.Result))
	// Pending is 202: accepted, not yet done. Exists changed nothing. Anything else
	// is what Lidarr did on an approval, a 201 as before.
	status := http.StatusCreated
	switch out.Result {
	case string(requests.ResultPending):
		status = http.StatusAccepted
	case string(requests.ResultExists):
		status = http.StatusOK
	}
	writeOutcome(w, status, out)
}

// writeOutcome answers with what happened and, when there is one, the record.
func writeOutcome(w http.ResponseWriter, status int, out requests.Outcome) {
	body := map[string]any{"result": out.Result}
	if out.Record.ID != 0 {
		body["request"] = out.Record
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// requestFailed answers a failed request, approval or decline. Messages are
// fixed and say what a person can act on; Lidarr's own words (a bad root folder,
// a missing profile) and addresses stay in the log, where they belong.
func (s *Server) requestFailed(w http.ResponseWriter, r *http.Request, err error, what string) {
	if s.playlistFailed(w, r, err, what) {
		return
	}
	var rejected *lidarr.RejectedError
	switch {
	case errors.Is(err, catalog.ErrInvalidID):
		http.Error(w, "invalid album or artist id", http.StatusBadRequest)
	case errors.Is(err, requests.ErrBadInput):
		http.Error(w, "A request needs the album's title and artist", http.StatusBadRequest)
	case errors.Is(err, requests.ErrForbidden):
		http.Error(w, "You do not have access to this", http.StatusForbidden)
	case errors.Is(err, requests.ErrNotFound):
		http.Error(w, "No such request", http.StatusNotFound)
	case errors.Is(err, requests.ErrNotPending):
		http.Error(w, "That request has already been decided", http.StatusConflict)
	case errors.Is(err, catalog.ErrRequestsDisabled):
		http.Error(w, "Requests are not enabled", http.StatusForbidden)
	case errors.Is(err, catalog.ErrNotInMetadata):
		http.Error(w, "This album cannot be requested yet: its details are not available. Try again later.", http.StatusUnprocessableEntity)
	case errors.Is(err, catalog.ErrUnavailable):
		s.log.Warn().Err(err).Msg(what + " failed: a service is unavailable")
		http.Error(w, "The library service is unavailable, try again later", http.StatusServiceUnavailable)
	case errors.Is(err, lidarr.ErrBadSettings):
		// Lidarr lacks something albumarr needs (the "None" metadata profile). The
		// details are on the Issues page, for an admin; a visitor is only told it is
		// not their doing.
		s.log.Error().Msg(fmt.Sprintf("%s: %s", what, err))
		http.Error(w, "Requests are not fully set up, so nothing was added. An admin can see what under Issues.", http.StatusBadGateway)
	case errors.As(err, &rejected):
		s.log.Error().Msg(fmt.Sprintf("%s: %s", what, rejected))
		http.Error(w, "The request was rejected. An admin should check the settings.", http.StatusBadGateway)
	default:
		if r.Context().Err() == nil {
			s.log.Error().Err(err).Msg(what + " failed")
		}
		http.Error(w, "Could not complete the request", http.StatusBadGateway)
	}
}

func (s *Server) handleListRequests(w http.ResponseWriter, r *http.Request) {
	scope := requests.Scope(r.URL.Query().Get("scope"))
	if scope == "" {
		scope = requests.ScopeMine
	}
	switch scope {
	case requests.ScopeMine, requests.ScopePending, requests.ScopeAll:
	default:
		http.Error(w, "scope must be mine, pending or all", http.StatusBadRequest)
		return
	}
	list, err := s.requests.List(who(r), scope)
	if err != nil {
		s.requestFailed(w, r, err, "listing requests")
		return
	}
	progress := map[string]catalog.Progress{}
	if s.progress != nil {
		var ids []string
		for _, rec := range list {
			if rec.State == requests.Approved && rec.Kind != requests.KindPlaylist {
				ids = append(ids, rec.AlbumID)
			}
		}
		if len(ids) > 0 {
			progress = s.progress.Progress(r.Context(), ids)
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, map[string]any{"scope": scope, "requests": list, "progress": progress})
}

// requestID reads the numeric ID in the path; a record's ID is a positive integer.
func requestID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.Error(w, "invalid request id", http.StatusBadRequest)
		return 0, false
	}
	return id, true
}

func (s *Server) handleApprove(w http.ResponseWriter, r *http.Request) {
	if !writeGuard(w, r) {
		return
	}
	id, ok := requestID(w, r)
	if !ok {
		return
	}
	p := who(r)
	out, err := s.requests.Approve(r.Context(), p, id)
	if err != nil {
		s.requestFailed(w, r, err, fmt.Sprintf("approving request %d", id))
		return
	}
	s.log.Info().Str("by", p.Sub).Msg(fmt.Sprintf("%s approved request %d (%s): %s", p.Name, id, out.Record.AlbumID, out.Result))
	writeOutcome(w, http.StatusOK, out)
}

func (s *Server) handleDeleteRequest(w http.ResponseWriter, r *http.Request) {
	if !writeGuard(w, r) {
		return
	}
	id, ok := requestID(w, r)
	if !ok {
		return
	}
	p := who(r)
	rec, err := s.requests.Delete(r.Context(), p, id)
	if err != nil {
		s.requestFailed(w, r, err, fmt.Sprintf("deleting request %d", id))
		return
	}
	s.log.Info().Str("by", p.Sub).Msg(fmt.Sprintf("%s deleted request %d (%s, %s, asked by %s)", p.Name, id, rec.AlbumID, rec.State, rec.Requester.Name))
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleDecline(w http.ResponseWriter, r *http.Request) {
	if !writeGuard(w, r) {
		return
	}
	id, ok := requestID(w, r)
	if !ok {
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	p := who(r)
	out, err := s.requests.Decline(r.Context(), p, id, body.Reason)
	if err != nil {
		s.requestFailed(w, r, err, fmt.Sprintf("declining request %d", id))
		return
	}
	s.log.Info().Str("by", p.Sub).Msg(fmt.Sprintf("%s declined request %d (%s)", p.Name, id, out.Record.AlbumID))
	writeOutcome(w, http.StatusOK, out)
}

// maxSettingsBody bounds a small JSON write: a few short fields.
const maxSettingsBody = 8 << 10

// decodeBody reads a small JSON body, refusing unknown fields and trailing data.
func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSettingsBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil || dec.More() {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return false
	}
	return true
}

// settingsFailure answers a failed settings call. Validation messages are written
// for the person at the page and are safe to show; anything else stays in the log.
func (s *Server) settingsFailure(w http.ResponseWriter, r *http.Request, err error) {
	var invalid *settings.ValidationError
	switch {
	case errors.Is(err, settings.ErrReadOnly):
		http.Error(w, "Settings are read-only", http.StatusForbidden)
	case errors.As(err, &invalid):
		http.Error(w, invalid.Message, http.StatusBadRequest)
	default:
		if r.Context().Err() == nil {
			s.log.Error().Err(err).Msg("settings call failed")
		}
		http.Error(w, "Could not save the settings", http.StatusInternalServerError)
	}
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, s.settings.View())
}

type settingsBody struct {
	Lidarr struct {
		URL              *string `json:"url"`
		APIKey           *string `json:"api_key"`
		RootFolder       *string `json:"root_folder"`
		QualityProfileID *int    `json:"quality_profile_id"`
		WebURL           *string `json:"web_url"`
	} `json:"lidarr"`
}

func (s *Server) handleSaveSettings(w http.ResponseWriter, r *http.Request) {
	if !writeGuard(w, r) {
		return
	}
	var body settingsBody
	if !decodeBody(w, r, &body) {
		return
	}
	l := body.Lidarr
	s.log.Info().Str("by", who(r).Sub).Msg(who(r).Name + " is changing the settings")
	res, err := s.settings.Patch(r.Context(), settings.Patch{
		URL: l.URL, APIKey: l.APIKey, RootFolder: l.RootFolder,
		QualityProfileID: l.QualityProfileID, WebURL: l.WebURL,
	})
	if err != nil {
		s.settingsFailure(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, map[string]any{"settings": res.View, "warning": res.Warning})
}

func (s *Server) handleTestSettings(w http.ResponseWriter, r *http.Request) {
	if !writeGuard(w, r) {
		return
	}
	var body struct {
		URL    string `json:"url"`
		APIKey string `json:"api_key"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	res, err := s.settings.Test(r.Context(), body.URL, body.APIKey)
	if err != nil {
		s.settingsFailure(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, res)
}

// handleIssues lists what is wrong. ?fresh=1 runs the checks again now, which is
// what the page's "Check again" does; otherwise a recent answer will do.
func (s *Server) handleIssues(w http.ResponseWriter, r *http.Request) {
	var list []issues.Issue
	if r.URL.Query().Get("fresh") == "1" {
		list = s.issues.Fresh(r.Context())
	} else {
		list = s.issues.Issues(r.Context())
	}
	if list == nil {
		list = []issues.Issue{}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, map[string]any{"issues": list, "count": issues.Count(list)})
}

// ---- notifications ----

func (s *Server) handleNotifications(w http.ResponseWriter, r *http.Request) {
	if s.notifyA == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, s.notifyA.View())
}

func (s *Server) handleSaveNotifications(w http.ResponseWriter, r *http.Request) {
	if s.notifyA == nil {
		http.NotFound(w, r)
		return
	}
	if !writeGuard(w, r) {
		return
	}
	var body struct {
		Ntfy struct {
			Enabled     *bool     `json:"enabled"`
			URL         *string   `json:"url"`
			Topic       *string   `json:"topic"`
			Tags        *string   `json:"tags"`
			Auth        *string   `json:"auth"`
			Username    *string   `json:"username"`
			Password    *string   `json:"password"`
			Token       *string   `json:"token"`
			Priority    *int      `json:"priority"`
			EmbedPoster *bool     `json:"embed_poster"`
			Types       *[]string `json:"types"`
			AppURL      *string   `json:"app_url"`
		} `json:"ntfy"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	n := body.Ntfy
	s.log.Info().Str("by", who(r).Sub).Msg(who(r).Name + " is changing the notification settings")
	v, err := s.notifyA.Patch(r.Context(), notify.Patch{
		Enabled: n.Enabled, URL: n.URL, Topic: n.Topic, Tags: n.Tags, Auth: n.Auth, Username: n.Username, Password: n.Password,
		Token: n.Token, Priority: n.Priority, EmbedPoster: n.EmbedPoster, Types: n.Types, AppURL: n.AppURL,
	})
	if err != nil {
		s.settingsFailure(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, map[string]any{"settings": v})
}

func (s *Server) handleTestNotifications(w http.ResponseWriter, r *http.Request) {
	if s.notifyA == nil {
		http.NotFound(w, r)
		return
	}
	if !writeGuard(w, r) {
		return
	}
	var body struct {
		URL      string `json:"url"`
		Topic    string `json:"topic"`
		Auth     string `json:"auth"`
		Username string `json:"username"`
		Password string `json:"password"`
		Token    string `json:"token"`
		Priority int    `json:"priority"`
		Tags     string `json:"tags"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	res, err := s.notifyA.Test(r.Context(), notify.TestInput{
		URL: body.URL, Topic: body.Topic, Auth: body.Auth, Username: body.Username, Password: body.Password, Token: body.Token, Priority: body.Priority, Tags: body.Tags,
	})
	if err != nil {
		s.settingsFailure(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, res)
}

func (s *Server) handleMyNotifications(w http.ResponseWriter, r *http.Request) {
	if s.notifyU == nil {
		http.NotFound(w, r)
		return
	}
	v, err := s.notifyU.View(who(r).Sub)
	if err != nil {
		s.settingsFailure(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, v)
}

func (s *Server) handleSaveMyNotifications(w http.ResponseWriter, r *http.Request) {
	if s.notifyU == nil {
		http.NotFound(w, r)
		return
	}
	if !writeGuard(w, r) {
		return
	}
	var body struct {
		Topic string    `json:"topic"`
		Types *[]string `json:"types"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	var types []string
	if body.Types != nil {
		types = append([]string{}, *body.Types...)
	}
	v, err := s.notifyU.Save(who(r).Sub, body.Topic, types)
	if err != nil {
		s.settingsFailure(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, v)
}

func (s *Server) handleTestMyNotifications(w http.ResponseWriter, r *http.Request) {
	if s.notifyU == nil {
		http.NotFound(w, r)
		return
	}
	if !writeGuard(w, r) {
		return
	}
	res, err := s.notifyU.Test(r.Context(), who(r).Sub)
	if err != nil {
		s.settingsFailure(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, res)
}

func (s *Server) handleUsers(w http.ResponseWriter, r *http.Request) {
	list, err := s.users.List()
	if err != nil {
		s.log.Error().Err(err).Msg("could not read the users list")
		http.Error(w, "Could not read the users", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, map[string]any{"users": list})
}

func (s *Server) handleSetApprover(w http.ResponseWriter, r *http.Request) {
	if !writeGuard(w, r) {
		return
	}
	var body struct {
		Sub      string `json:"sub"`
		Approver *bool  `json:"approver"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	if body.Sub == "" || body.Approver == nil {
		http.Error(w, "sub and approver are required", http.StatusBadRequest)
		return
	}
	switch err := s.users.SetApprover(body.Sub, *body.Approver); {
	case errors.Is(err, users.ErrNotFound):
		http.Error(w, "No such user", http.StatusNotFound)
		return
	case err != nil:
		s.log.Error().Err(err).Msg("could not save an approver change")
		http.Error(w, "Could not save the change", http.StatusInternalServerError)
		return
	}
	s.log.Info().Str("by", who(r).Sub).Str("user", body.Sub).Bool("approver", *body.Approver).
		Msg(fmt.Sprintf("%s set approver=%v for %s", who(r).Name, *body.Approver, body.Sub))
	s.handleUsers(w, r)
}

// handleSetSoulSyncProfile links a person to the SoulSync profile their playlists
// are made in, or unlinks them (profile null), after which the next approval
// matches them by name again. The ID is not checked against SoulSync here: the
// list the page offers comes from SoulSync, and SoulSync refuses an unknown one.
func (s *Server) handleSetSoulSyncProfile(w http.ResponseWriter, r *http.Request) {
	if !writeGuard(w, r) {
		return
	}
	var body struct {
		Sub     string `json:"sub"`
		Profile *int64 `json:"profile"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	if body.Sub == "" || (body.Profile != nil && *body.Profile <= 0) {
		http.Error(w, "sub is required, and profile is a positive number or null", http.StatusBadRequest)
		return
	}
	switch err := s.users.SetSoulSyncProfile(body.Sub, body.Profile); {
	case errors.Is(err, users.ErrNotFound):
		http.Error(w, "No such user", http.StatusNotFound)
		return
	case err != nil:
		s.log.Error().Err(err).Msg("could not save a SoulSync profile link")
		http.Error(w, "Could not save the change", http.StatusInternalServerError)
		return
	}
	linked := "none"
	if body.Profile != nil {
		linked = fmt.Sprint(*body.Profile)
	}
	s.log.Info().Str("by", who(r).Sub).Str("user", body.Sub).Str("soulsync_profile", linked).
		Msg(fmt.Sprintf("%s linked %s to SoulSync profile %s", who(r).Name, body.Sub, linked))
	s.handleUsers(w, r)
}

// handleSoulSyncProfiles lists SoulSync's profiles, for linking people to them,
// with the one each unlinked person's name matches (what the next approval would
// pick). Without SoulSync the list is empty and enabled is false.
func (s *Server) handleSoulSyncProfiles(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	list, err := s.users.List()
	if err != nil {
		s.log.Error().Err(err).Msg("could not read the users list")
		http.Error(w, "Could not read the users", http.StatusInternalServerError)
		return
	}
	if s.lists == nil || !s.lists.PlaylistsEnabled() {
		writeJSON(w, map[string]any{"enabled": false, "profiles": []soulsync.Profile{}, "matches": map[string]int64{}})
		return
	}
	profiles, err := s.lists.SoulSyncProfiles(r.Context())
	if err != nil {
		s.requestFailed(w, r, err, "listing SoulSync profiles")
		return
	}
	matches := map[string]int64{}
	for _, u := range list {
		if u.SoulSyncProfile != nil {
			continue
		}
		if id, ok := requests.MatchProfile(profiles, u.Name); ok {
			matches[u.Sub] = id
		}
	}
	writeJSON(w, map[string]any{"enabled": true, "profiles": profiles, "matches": matches})
}

func (s *Server) handleCover(w http.ResponseWriter, r *http.Request) {
	size := 250
	switch r.URL.Query().Get("size") {
	case "", "250":
	case "500":
		size = 500
	default:
		http.Error(w, "size must be 250 or 500", http.StatusBadRequest)
		return
	}

	data, contentType, err := s.covers.Front(r.Context(), r.PathValue("id"), size)
	switch {
	case errors.Is(err, coverart.ErrInvalid):
		http.Error(w, "invalid album id", http.StatusBadRequest)
		return
	case errors.Is(err, coverart.ErrNoCover):
		w.Header().Set("Cache-Control", "public, max-age=3600")
		http.Error(w, "no cover", http.StatusNotFound)
		return
	case err != nil:
		if r.Context().Err() == nil {
			s.log.Warn().Err(err).Msg("cover fetch failed")
		}
		http.Error(w, "cover unavailable", http.StatusBadGateway)
		return
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(data)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
