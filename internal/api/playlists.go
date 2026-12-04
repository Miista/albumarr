package api

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/Miista/soulseerr/internal/requests"
	"github.com/Miista/soulseerr/internal/soulsync"
)

// playlistLink is what the page sends: the link as pasted, and what SoulSync's own
// link detection (run in the page) made of it.
type playlistLink struct {
	Source string `json:"source"`
	URL    string `json:"url"`
	ID     string `json:"id"`
}

// handlePlaylistPreview sends every track: the page lists the first few and shows the
// rest when asked, without asking SoulSync to read the playlist again.
func (s *Server) handlePlaylistPreview(w http.ResponseWriter, r *http.Request) {
	if s.lists == nil {
		http.NotFound(w, r)
		return
	}
	if !writeGuard(w, r) {
		return
	}
	var body playlistLink
	if !decodeBody(w, r, &body) {
		return
	}
	pl, err := s.lists.ResolvePlaylist(r.Context(), who(r), body.Source, body.URL, body.ID)
	if err != nil {
		s.requestFailed(w, r, err, "reading a "+body.Source+" playlist link")
		return
	}
	type track struct {
		Title  string `json:"title"`
		Artist string `json:"artist"`
	}
	tracks := make([]track, 0, len(pl.Tracks))
	for _, t := range pl.Tracks {
		tracks = append(tracks, track{Title: t.TrackName, Artist: t.ArtistName})
	}
	out := map[string]any{
		"source": pl.Source, "name": pl.Name, "owner": pl.Owner, "image": pl.Image, "url": pl.URL,
		"trackCount": len(pl.Tracks), "tracks": tracks,
	}
	if rec, found, err := s.lists.PendingPlaylist(pl); err == nil && found {
		out["request"] = rec
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, out)
}

// handleTracksRequest asks for some tracks of an album, named by recording. The
// album and its tracks are read again on the server; only the IDs are taken
// from the page.
func (s *Server) handleTracksRequest(w http.ResponseWriter, r *http.Request) {
	if s.lists == nil {
		http.NotFound(w, r)
		return
	}
	if !writeGuard(w, r) {
		return
	}
	var body struct {
		Recordings []string `json:"recordings"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	p := who(r)
	id := r.PathValue("id")
	out, err := s.lists.SubmitTracks(r.Context(), p, id, body.Recordings)
	if err != nil {
		s.requestFailed(w, r, err, "request for tracks of "+id)
		return
	}
	s.log.Info().Str("by", p.Sub).Msg(fmt.Sprintf("%s requested %d tracks of %s: %s", p.Username, out.Record.Tracks, id, out.Result))
	status := http.StatusCreated
	if out.Result == string(requests.ResultPending) {
		status = http.StatusAccepted
	}
	writeOutcome(w, status, out)
}

func (s *Server) handlePlaylistRequest(w http.ResponseWriter, r *http.Request) {
	if s.lists == nil {
		http.NotFound(w, r)
		return
	}
	if !writeGuard(w, r) {
		return
	}
	var body playlistLink
	if !decodeBody(w, r, &body) {
		return
	}
	p := who(r)
	out, err := s.lists.SubmitPlaylist(r.Context(), p, body.Source, body.URL, body.ID)
	if err != nil {
		s.requestFailed(w, r, err, "request for a "+body.Source+" playlist")
		return
	}
	s.log.Info().Str("by", p.Sub).Msg(fmt.Sprintf("%s requested playlist %s: %s", p.Username, out.Record.AlbumID, out.Result))
	status := http.StatusCreated
	if out.Result == string(requests.ResultPending) {
		status = http.StatusAccepted
	}
	writeOutcome(w, status, out)
}

// playlistFailed answers what went wrong with SoulSync, if it was SoulSync. Its own
// words for a link it turned down are meant for whoever pasted it, so they are shown.
func (s *Server) playlistFailed(w http.ResponseWriter, r *http.Request, err error, what string) bool {
	var rejected *soulsync.RejectedError
	var noProfile *requests.NoProfileError
	switch {
	case errors.Is(err, requests.ErrBadTracks):
		http.Error(w, "Pick one or more of this album's tracks", http.StatusBadRequest)
	case errors.As(err, &noProfile):
		// Only approvers get here (a plain user's request just waits), and what to
		// do about it is theirs or an admin's to do, so it is said in full.
		s.log.Info().Msg(fmt.Sprintf("%s: %s", what, noProfile))
		// 422, not 409: the page reads a 409 as "someone else decided it first".
		http.Error(w, noProfile.Error(), http.StatusUnprocessableEntity)
	case errors.Is(err, soulsync.ErrBadLink):
		http.Error(w, "That link is not one soulseerr can read. Paste a playlist link from Spotify, Apple Music, Deezer or YouTube.", http.StatusBadRequest)
	case errors.Is(err, soulsync.ErrNotPlaylist):
		http.Error(w, "That is an album or a song, not a playlist. Search for the album instead.", http.StatusUnprocessableEntity)
	case errors.As(err, &rejected):
		s.log.Info().Msg(fmt.Sprintf("%s: %s", what, rejected))
		http.Error(w, rejected.Message, http.StatusUnprocessableEntity)
	case errors.Is(err, soulsync.ErrReadOnlyKey):
		s.log.Error().Msg(what + ": SoulSync's API key is read-only, playlist requests are off")
		http.Error(w, "Playlist requests are not fully set up, so nothing was sent. An admin can see what under Issues.", http.StatusBadGateway)
	case errors.Is(err, soulsync.ErrNotConfigured):
		http.Error(w, "Playlist requests are not enabled", http.StatusForbidden)
	case errors.Is(err, soulsync.ErrUnavailable), errors.Is(err, soulsync.ErrBusy):
		s.log.Warn().Err(err).Msg(what + " failed: SoulSync is unavailable")
		http.Error(w, "The playlist service is unavailable, try again later", http.StatusServiceUnavailable)
	default:
		return false
	}
	return true
}
