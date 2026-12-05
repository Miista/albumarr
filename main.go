// soulseerr: a small request front end for SoulSync. Search for an album, see at a
// glance whether it is already in the library, and open it for details and a
// track list. Ask for the whole album, some of its tracks, or a pasted playlist:
// once an approver says yes it goes to SoulSync, onto the asker's own wishlist
// (or as their playlist), and SoulSync does the rest.
//
// Three sources, each doing what it is best at: MusicBrainz answers searches,
// Lidarr's hosted metadata service gives an album's details and tracks (and
// its image CDN the covers), and SoulSync says what is already in the library.
//
// SoulSync is set by environment variables (see the README); the notification
// settings are on the settings page, where an environment variable can pin any
// of them. There is login (authy): a local account, or OIDC, with roles from groups.
// With the login switched off the server binds to loopback only by default.
package main

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/miista/authy"
	"github.com/rs/zerolog"

	"github.com/Miista/soulseerr/internal/api"
	"github.com/Miista/soulseerr/internal/auth"
	"github.com/Miista/soulseerr/internal/catalog"
	"github.com/Miista/soulseerr/internal/coverart"
	"github.com/Miista/soulseerr/internal/db"
	"github.com/Miista/soulseerr/internal/httplog"
	"github.com/Miista/soulseerr/internal/issues"
	"github.com/Miista/soulseerr/internal/lidarrmeta"
	"github.com/Miista/soulseerr/internal/musicbrainz"
	"github.com/Miista/soulseerr/internal/notify"
	"github.com/Miista/soulseerr/internal/requests"
	"github.com/Miista/soulseerr/internal/settings"
	"github.com/Miista/soulseerr/internal/soulsync"
	"github.com/Miista/soulseerr/internal/users"
)

// defaultAddr is loopback on purpose: until a login is set up (the first visitor to a
// fresh install creates the admin account), nothing but this machine should be able to
// reach the app unless the operator opts in.
const defaultAddr = "127.0.0.1:8768"

// defaultDataDir holds soulseerr.db (settings, users, requests), its backup copy and the
// login's state (auth/).
const defaultDataDir = "/app/data"

// sessionTTL is how long a sign-in lasts without use, and so how long a change of
// someone's groups at the identity provider can go unnoticed.
const sessionTTL = 12 * time.Hour

// staticFiles is the frontend (HTML, JS, CSS), compiled into the binary so
// soulseerr ships as a single file.
//
//go:embed web/static
var staticFiles embed.FS

func main() {
	if handled, code := command(os.Args[1:], os.Getenv, os.Stdout, os.Stderr); handled {
		os.Exit(code)
	}
	logger := newLogger(os.Getenv("SOULSEERR_SETTING_LOG_LEVEL"))
	// Every request soulseerr makes (MusicBrainz, the metadata service, the cover CDN,
	// Lidarr, ntfy, the identity provider) goes through the default transport, so one
	// wrapper writes them all down.
	http.DefaultTransport = httplog.Transport(http.DefaultTransport, logger)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// MusicBrainz requires a contact in the User-Agent. There is deliberately
	// no default: it is the operator's to choose, and it is only ever sent to
	// MusicBrainz.
	contact := os.Getenv("SOULSEERR_SETTING_MUSICBRAINZ_CONTACT")
	mbURL := os.Getenv("SOULSEERR_SETTING_MUSICBRAINZ_URL") // default: the public MusicBrainz
	var (
		mb  *musicbrainz.Client
		err error
	)
	if mbURL != "" {
		requireHTTPURL(logger, "SOULSEERR_SETTING_MUSICBRAINZ_URL", mbURL)
		mb, err = musicbrainz.NewAt(mbURL, contact)
	} else {
		mb, err = musicbrainz.New(contact)
	}
	if err != nil {
		logger.Fatal().Msg("SOULSEERR_SETTING_MUSICBRAINZ_CONTACT must be set to an email address or a project URL: MusicBrainz requires a way to contact whoever runs an application")
	}

	metaURL := os.Getenv("SOULSEERR_SETTING_METADATA_URL") // default: Lidarr's hosted metadata service
	if metaURL != "" {
		requireHTTPURL(logger, "SOULSEERR_SETTING_METADATA_URL", metaURL)
	}
	coverURL := os.Getenv("SOULSEERR_SETTING_COVER_URL") // default: Lidarr's image CDN
	if coverURL != "" {
		requireHTTPURL(logger, "SOULSEERR_SETTING_COVER_URL", coverURL)
	}

	addr := os.Getenv("SOULSEERR_ADDR")
	if addr == "" {
		addr = defaultAddr
	}

	dataDir := os.Getenv("SOULSEERR_DATA_DIR")
	if dataDir == "" {
		dataDir = defaultDataDir
	}
	for _, gone := range []string{"SOULSEERR_SETTING_LIDARR_URL", "SOULSEERR_SETTING_LIDARR_API_KEY", "SOULSEERR_SETTING_LIDARR_ROOT_FOLDER",
		"SOULSEERR_SETTING_LIDARR_QUALITY_PROFILE_ID", "SOULSEERR_SETTING_LIDARR_WEB_URL", "SOULSEERR_SETTING_LIDARR_METADATA_PROFILE_ID"} {
		if _, set := os.LookupEnv(gone); set {
			logger.Warn().Msg(gone + " is no longer used: everything is requested from SoulSync")
		}
	}
	database, err := db.Open(dataDir)
	if err != nil {
		logger.Fatal().Err(err).Msg("cannot open the database in " + dataDir + permissionHint(err))
	}
	defer database.Close()
	go backupLoop(ctx, logger, database, dataDir)

	// Login. authy is on unless SOULSEERR_AUTH_DISABLED=true: with no SOULSEERR_OIDC_*
	// the first visitor creates a local account (the admin); with them the identity
	// provider signs people in, and SOULSEERR_LOCAL_ENABLED=true keeps the local
	// account next to it as a way in when the provider is down.
	// soulseerr asks the provider for groups, which is how admin and user are told
	// apart. Sessions are shorter than authy's week because a person's groups
	// are only read when they sign in: a change at the provider reaches soulseerr
	// at the next sign-in, so this is also how long a demotion can take.
	gate, err := authy.FromEnv(ctx, "soulseerr",
		authy.WithScopes("openid", "profile", "email", "groups"),
		authy.WithSessionTTL(sessionTTL),
		// Browsers fetch these without the session (Safari for the tab icon, iOS for
		// the home screen), so behind the login they would get a 401 and no icon.
		authy.WithPublicPaths("/favicon.png", "/apple-touch-icon.png"),
		authy.WithDataDir(filepath.Join(dataDir, "auth")))
	if err != nil {
		logger.Fatal().Err(err).Msg("login is misconfigured")
	}
	known := users.New(database)
	roles := auth.ConfigFromEnv(gate != nil)
	switch {
	case gate == nil:
		logger.Warn().Msg("login is OFF (SOULSEERR_AUTH_DISABLED): everyone who can reach this port is an admin")
	case roles.AdminGroup == "":
		logger.Warn().Msg("SOULSEERR_ROLE_ADMIN_GROUP is not set: no one signing in through OIDC is an admin, only the local account (if enabled)")
	}

	// Everything is requested from SoulSync: albums and their tracks onto the
	// requester's wishlist, playlists as their mirrors. SoulSync also says what is
	// already in the library.
	// Where SoulSync is comes from the settings page, or an environment variable
	// that pins it; a change on the page applies at once.
	if v := os.Getenv("SOULSEERR_SETTING_SOULSYNC_URL"); v != "" {
		requireHTTPURL(logger, "SOULSEERR_SETTING_SOULSYNC_URL", v)
	}
	soul := soulsync.New("", "")
	soulSettings, err := soulsync.NewSettings(soulsync.NewSettingsStore(database), soul, logger)
	if err != nil {
		logger.Fatal().Err(err).Msg("cannot read the SoulSync settings from the database")
	}
	switch r := soulSettings.Resolved(); {
	case !r.Configured():
		logger.Warn().Msg("SoulSync is not set up: set its address and API key on the settings page. Until then nothing can be requested")
	default:
		// soulseerr saves requests for other people's profiles, which only an admin
		// key may. A read key turns requests off; a SoulSync that does not answer
		// yet is not held against the key, and the Issues page checks again.
		func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			switch err := soul.Check(ctx); {
			case errors.Is(err, soulsync.ErrReadOnlyKey):
				logger.Error().Msg("SoulSync's API key is a read-only key: requests are off until it is an admin key")
			case err != nil:
				logger.Warn().Err(err).Msg("could not check SoulSync's API key; requests stay on, see the Issues page")
			}
		}()
	}

	cat := catalog.New(mb, lidarrmeta.New(metaURL), soul)
	mux := http.NewServeMux()
	flow := requests.NewService(requests.NewStore(database))
	flow.SetPlaylists(soul, known)
	flow.SetAlbums(cat)
	authn := auth.New(roles, known, logger)

	// Notifications through ntfy. Sending happens in a worker, never in a request.
	ntfyStore, err := notify.NewStore(database)
	if err != nil {
		logger.Fatal().Err(err).Msg("cannot read the notification settings from the database")
	}
	ntfy := notify.NewClient()
	notifySettings := notify.NewSettings(ntfyStore, ntfy, logger)
	dispatcher := notify.NewDispatcher(notifySettings, ntfyStore, ntfy, logger)
	flow.SetObserver(dispatcher)
	go dispatcher.Run(ctx)

	// Live checks, remembered briefly: the nav asks on every page load.
	problems := issues.Combine(30*time.Second, authn, notifySettings, soul)
	covers := coverart.New(coverURL)
	cat.SetPhotos(covers)
	api.New(cat, covers, authn, known, flow, problems, logger).
		Artists(cat).
		SoulSync(soulSettings).
		Playlists(flow).
		Notifications(notifySettings, notify.NewUserSettings(ntfyStore, notifySettings, ntfy, logger)).
		Routes(mux)

	static, err := fs.Sub(staticFiles, "web/static")
	if err != nil {
		logger.Fatal().Err(err).Msg("embedded frontend assets missing")
	}
	mux.Handle("/", noCache(http.FileServer(http.FS(static))))
	if gate == nil {
		// The page loads authy's /auth/client.js to learn whether a login is in
		// place (it sets an attribute that shows the Sign out link). With no gate
		// there is no such route, and a missing script is a console error. An empty
		// script says the same thing, quietly: the attribute is never set.
		mux.HandleFunc("GET /auth/client.js", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
		})
	}

	httpServer := &http.Server{
		Addr:              addr,
		Handler:           httplog.Access(logger)(gate.Wrap(mux)), // every request is logged; the gate is a no-op with the login off
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		logger.Info().Msg(fmt.Sprintf("starting soulseerr %s on %s, settings in %s", version, addr, dataDir))
		if gate == nil && !isLoopback(addr) {
			logger.Warn().Msg("listening beyond loopback with no login: anyone who can reach this port can request albums into your SoulSync and change soulseerr's settings" + readOnlyHint())
		}
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Fatal().Err(err).Msg("server stopped")
		}
	}()

	<-ctx.Done()
	logger.Info().Msg("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutdownCtx)
}

// readOnlyHint tells the operator how to stop the settings page being used by
// whoever can reach the port.
func readOnlyHint() string {
	if settings.ReadOnly() {
		return ""
	}
	return " (set SOULSEERR_SETTINGS_READONLY=true to lock the settings page)"
}

// backupEvery is how often a consistent copy of the database is written for the
// backup job to pick up. A file-level copy of the live database can catch it
// mid-write, so restic should cover backup/, not soulseerr.db.
const backupEvery = 6 * time.Hour

// backupLoop writes dataDir/backup/soulseerr.db now and then every backupEvery,
// until ctx ends. A failed copy is logged and tried again next time.
func backupLoop(ctx context.Context, logger zerolog.Logger, database *db.DB, dataDir string) {
	dest := filepath.Join(dataDir, "backup", db.File)
	for {
		if err := database.Backup(ctx, dest); err != nil && ctx.Err() == nil {
			logger.Error().Err(err).Msg("could not write the database backup copy")
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backupEvery):
		}
	}
}

// requireHTTPURL stops the process unless value is an absolute http(s) URL.
func requireHTTPURL(logger zerolog.Logger, name, value string) {
	if u, err := url.Parse(value); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		logger.Fatal().Msg(name + " must be an http(s) URL")
	}
}

// isLoopback reports whether addr (host:port) binds only to the local machine.
// An empty host (":8768") listens on every interface.
func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// noCache makes the browser revalidate the frontend on every load, so a new
// build is never masked by a stale cached script.
func noCache(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		next.ServeHTTP(w, r)
	})
}
