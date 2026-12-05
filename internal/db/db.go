// Package db opens soulseerr's one SQLite database, soulseerr.db in the data
// directory, and keeps its schema up to date. Settings, users and requests all
// live in it, so there is one file to back up and one place their consistency
// is decided.
//
// The driver is modernc.org/sqlite, pure Go, because soulseerr is cross-compiled
// with CGO disabled into a distroless static image.
package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// File is the database's name inside the data directory.
const File = "soulseerr.db"

// DB is the open database.
type DB struct {
	*sql.DB
	path string
}

// Open opens (creating if need be) dataDir/soulseerr.db and migrates it to the
// current schema. The directory is 0700 and the file 0600: it holds the
// notification credentials. A database written by a newer soulseerr is refused rather than
// guessed at.
func Open(dataDir string) (*DB, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("creating data dir: %w", err)
	}
	path := filepath.Join(dataDir, File)
	// SQLite creates a file with the process's default mode, which is group and
	// world readable under a common umask. Create it ourselves, owner only; an
	// empty file is a valid new database. Its -wal and -shm files copy its mode.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("creating %s: %w", path, err)
	}
	f.Close()
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, fmt.Errorf("securing %s: %w", path, err)
	}

	// WAL lets reads proceed during a write; foreign keys are off in SQLite unless
	// asked for; busy_timeout waits instead of failing when the file is locked.
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=synchronous(FULL)"
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", path, err)
	}
	// One connection: every read and write is serialised, so a transaction that
	// reads and then writes can never fail with "database is locked" because
	// another writer got in between. At this scale nothing needs more.
	sqlDB.SetMaxOpenConns(1)

	d := &DB{DB: sqlDB, path: path}
	if err := d.migrate(); err != nil {
		sqlDB.Close()
		return nil, err
	}
	return d, nil
}

// Path is the database file.
func (d *DB) Path() string { return d.path }

// migrations are applied in order, each in its own transaction, and recorded in
// PRAGMA user_version. Once something has shipped, never edit a migration: add the
// next.
var migrations = []string{
	// 1: the Lidarr connection (one row), everyone who has signed in, and the
	// request records.
	//
	// Requests: declined and approved ones stay as history; only a pending one is
	// "open", and the partial unique index lets exactly one album be pending at a
	// time, so two clicks or two people at once cannot make two. Approved records do
	// not block a new request: if the album has since left Lidarr it can be asked for
	// again, and Lidarr's own state, not this table, says whether it is wanted.
	//
	// There is no metadata profile setting: every requested artist gets the profile
	// named "None", looked up in Lidarr when it is needed.
	`CREATE TABLE lidarr (
		id                 INTEGER PRIMARY KEY CHECK (id = 1),
		url                TEXT    NOT NULL DEFAULT '',
		api_key            TEXT    NOT NULL DEFAULT '',
		root_folder        TEXT    NOT NULL DEFAULT '',
		quality_profile_id INTEGER NOT NULL DEFAULT 0
	);
	INSERT INTO lidarr (id) VALUES (1);

	CREATE TABLE users (
		sub        TEXT    PRIMARY KEY,
		name       TEXT    NOT NULL,
		email      TEXT    NOT NULL DEFAULT '',
		local      INTEGER NOT NULL DEFAULT 0,
		approver   INTEGER NOT NULL DEFAULT 0,
		first_seen INTEGER NOT NULL,
		last_seen  INTEGER NOT NULL
	);

	CREATE TABLE requests (
		id              INTEGER PRIMARY KEY AUTOINCREMENT,
		album_id        TEXT    NOT NULL,
		title           TEXT    NOT NULL,
		artist          TEXT    NOT NULL,
		requester_sub   TEXT    NOT NULL,
		requester_name  TEXT    NOT NULL,
		state           TEXT    NOT NULL CHECK (state IN ('pending', 'approved', 'declined')),
		decided_by_sub  TEXT    NOT NULL DEFAULT '',
		decided_by_name TEXT    NOT NULL DEFAULT '',
		decided_at      INTEGER NOT NULL DEFAULT 0,
		auto            INTEGER NOT NULL DEFAULT 0,
		decline_reason  TEXT    NOT NULL DEFAULT '',
		lidarr_result   TEXT    NOT NULL DEFAULT '',
		created_at      INTEGER NOT NULL,
		CHECK (state = 'pending' OR decided_at > 0)
	);
	CREATE UNIQUE INDEX requests_one_pending ON requests (album_id) WHERE state = 'pending';
	CREATE INDEX requests_by_state     ON requests (state, created_at);
	CREATE INDEX requests_by_requester ON requests (requester_sub, created_at);`,

	// 2: a request keeps the artist's MusicBrainz ID that came with the album, so an
	// approval can add it without asking anyone else. Requests made before this
	// have none: the ones already decided stay as history, but one still pending
	// could never be approved, so it is closed with a reason that says to ask again.
	`ALTER TABLE requests ADD COLUMN artist_id TEXT NOT NULL DEFAULT '';
	UPDATE requests
	   SET state = 'declined', decided_by_sub = 'soulseerr', decided_by_name = 'soulseerr',
	       decided_at = CAST(strftime('%s', 'now') AS INTEGER),
	       decline_reason = 'This was requested before soulseerr recorded the artist, so it cannot be approved. Please request it again.'
	 WHERE state = 'pending';`,

	// 3: notifications. One row for the ntfy server (the shared channel, and where
	// everyone's own topic lives), each person's own topic and the events they want,
	// and a flag so an approved request is told "available" only once.
	//
	// enabled_since is when notifications were first switched on: "available" is only
	// checked for requests decided after it, so turning them on never replays the
	// backlog. A topic may belong to one person (case-insensitively), so nobody
	// receives someone else's request news.
	`ALTER TABLE requests ADD COLUMN available_notified INTEGER NOT NULL DEFAULT 0;

	CREATE TABLE ntfy (
		id            INTEGER PRIMARY KEY CHECK (id = 1),
		enabled       INTEGER NOT NULL DEFAULT 0,
		enabled_since INTEGER NOT NULL DEFAULT 0,
		url           TEXT    NOT NULL DEFAULT '',
		topic         TEXT    NOT NULL DEFAULT '',
		tags          TEXT    NOT NULL DEFAULT '',
		auth          TEXT    NOT NULL DEFAULT 'none' CHECK (auth IN ('none', 'basic', 'token')),
		username      TEXT    NOT NULL DEFAULT '',
		password      TEXT    NOT NULL DEFAULT '',
		token         TEXT    NOT NULL DEFAULT '',
		priority      INTEGER NOT NULL DEFAULT 3 CHECK (priority BETWEEN 1 AND 5),
		embed_poster  INTEGER NOT NULL DEFAULT 0,
		types         TEXT    NOT NULL DEFAULT 'pending,auto_approved,approved,declined,available,failed',
		app_url       TEXT    NOT NULL DEFAULT ''
	);
	INSERT INTO ntfy (id) VALUES (1);

	CREATE TABLE user_notifications (
		sub        TEXT    PRIMARY KEY,
		topic      TEXT    NOT NULL,
		types      TEXT    NOT NULL DEFAULT 'approved,declined,available,failed',
		updated_at INTEGER NOT NULL
	);
	CREATE UNIQUE INDEX user_notifications_topic ON user_notifications (topic COLLATE NOCASE);`,

	// 4: the address Lidarr is opened at in a browser, for the admin's "Open in
	// Lidarr" link. It is not the address soulseerr talks to (that one is usually
	// only reachable from the server), so it is its own optional setting.
	`ALTER TABLE lidarr ADD COLUMN web_url TEXT NOT NULL DEFAULT '';`,

	// 5: playlist requests, handed to SoulSync instead of Lidarr. They share the table
	// and the flow with albums. album_id holds "playlist:<source>:<key>" for them, so
	// the one-pending index covers playlists too; source and link are what was
	// pasted, track_count and image what SoulSync read from it, and target the
	// mirrored playlist's ID in SoulSync once approved.
	`ALTER TABLE requests ADD COLUMN kind        TEXT    NOT NULL DEFAULT 'album' CHECK (kind IN ('album', 'playlist'));
	ALTER TABLE requests ADD COLUMN source      TEXT    NOT NULL DEFAULT '';
	ALTER TABLE requests ADD COLUMN link        TEXT    NOT NULL DEFAULT '';
	ALTER TABLE requests ADD COLUMN image       TEXT    NOT NULL DEFAULT '';
	ALTER TABLE requests ADD COLUMN track_count INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE requests ADD COLUMN target      TEXT    NOT NULL DEFAULT '';`,

	// 6: the SoulSync profile a person's playlists are made in. NULL until an admin
	// links it, or until the first approval links it by matching the person's name
	// to a profile's. SoulSync cannot be asked by the identity provider's subject.
	`ALTER TABLE users ADD COLUMN soulsync_profile INTEGER;`,

	// 7: track requests, some tracks of an album put on the requester's SoulSync
	// wishlist. items holds the chosen tracks as JSON. SQLite cannot change a
	// CHECK, so the table is rebuilt with 'tracks' allowed and everything copied.
	`CREATE TABLE requests_new (
		id                 INTEGER PRIMARY KEY AUTOINCREMENT,
		album_id           TEXT    NOT NULL,
		title              TEXT    NOT NULL,
		artist             TEXT    NOT NULL,
		requester_sub      TEXT    NOT NULL,
		requester_name     TEXT    NOT NULL,
		state              TEXT    NOT NULL CHECK (state IN ('pending', 'approved', 'declined')),
		decided_by_sub     TEXT    NOT NULL DEFAULT '',
		decided_by_name    TEXT    NOT NULL DEFAULT '',
		decided_at         INTEGER NOT NULL DEFAULT 0,
		auto               INTEGER NOT NULL DEFAULT 0,
		decline_reason     TEXT    NOT NULL DEFAULT '',
		lidarr_result      TEXT    NOT NULL DEFAULT '',
		created_at         INTEGER NOT NULL,
		artist_id          TEXT    NOT NULL DEFAULT '',
		available_notified INTEGER NOT NULL DEFAULT 0,
		kind               TEXT    NOT NULL DEFAULT 'album' CHECK (kind IN ('album', 'playlist', 'tracks')),
		source             TEXT    NOT NULL DEFAULT '',
		link               TEXT    NOT NULL DEFAULT '',
		image              TEXT    NOT NULL DEFAULT '',
		track_count        INTEGER NOT NULL DEFAULT 0,
		target             TEXT    NOT NULL DEFAULT '',
		items              TEXT    NOT NULL DEFAULT '',
		CHECK (state = 'pending' OR decided_at > 0)
	);
	INSERT INTO requests_new (id, album_id, title, artist, requester_sub, requester_name, state, decided_by_sub,
		decided_by_name, decided_at, auto, decline_reason, lidarr_result, created_at, artist_id, available_notified,
		kind, source, link, image, track_count, target)
	SELECT id, album_id, title, artist, requester_sub, requester_name, state, decided_by_sub,
		decided_by_name, decided_at, auto, decline_reason, lidarr_result, created_at, artist_id, available_notified,
		kind, source, link, image, track_count, target FROM requests;
	DROP TABLE requests;
	ALTER TABLE requests_new RENAME TO requests;
	CREATE UNIQUE INDEX requests_one_pending ON requests (album_id) WHERE state = 'pending';
	CREATE INDEX requests_by_state     ON requests (state, created_at);
	CREATE INDEX requests_by_requester ON requests (requester_sub, created_at);`,

	// 8: everything is requested from SoulSync now, so what was Lidarr's goes: its
	// settings table (which held its API key), the flag the arrival check kept, and
	// the approval result's Lidarr-specific name.
	`DROP TABLE lidarr;
	ALTER TABLE requests DROP COLUMN available_notified;
	ALTER TABLE requests RENAME COLUMN lidarr_result TO result;`,

	// 9: the SoulSync connection, set on the settings page (one row). An
	// environment variable still wins over it.
	`CREATE TABLE soulsync (
		id      INTEGER PRIMARY KEY CHECK (id = 1),
		url     TEXT    NOT NULL DEFAULT '',
		api_key TEXT    NOT NULL DEFAULT ''
	);
	INSERT INTO soulsync (id) VALUES (1);`,
}

func (d *DB) migrate() error {
	var have int
	if err := d.QueryRow(`PRAGMA user_version`).Scan(&have); err != nil {
		return fmt.Errorf("reading the schema version: %w", err)
	}
	if have > len(migrations) {
		return fmt.Errorf("%s is from a newer soulseerr (schema %d, this one knows %d): refusing to open it", d.path, have, len(migrations))
	}
	for i := have; i < len(migrations); i++ {
		tx, err := d.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migrating to schema %d: %w", i+1, err)
		}
		if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, i+1)); err != nil {
			tx.Rollback()
			return fmt.Errorf("recording schema %d: %w", i+1, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("migrating to schema %d: %w", i+1, err)
		}
	}
	return nil
}

// Backup writes a consistent copy of the database to dest, atomically: the
// copy is made next to dest and renamed into place, so a reader (the backup
// job) sees the old copy or the new one, never half of one. Copying the live
// file instead can capture a database and its write-ahead log from two moments.
// The copy is 0600, as it holds the same secrets.
func (d *DB) Backup(ctx context.Context, dest string) error {
	if strings.ContainsRune(dest, 0) {
		return errors.New("db: bad backup path")
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return err
	}
	tmp := dest + ".tmp"
	if err := os.Remove(tmp); err != nil && !os.IsNotExist(err) {
		return err
	}
	// VACUUM INTO needs a target that does not exist; the path is quoted as an
	// SQL string, and ' is doubled, because it cannot be a bound parameter.
	if _, err := d.ExecContext(ctx, `VACUUM INTO '`+strings.ReplaceAll(tmp, `'`, `''`)+`'`); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("backing up: %w", err)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dest); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// Close closes the database, folding the write-ahead log back into the file.
func (d *DB) Close() error { return d.DB.Close() }
