package db

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func open(t *testing.T) (*DB, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "nested", "data")
	d, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d, dir
}

// Migration 7 rebuilds the requests table; every request made before must come
// through it as it was, and the one-pending rule must still hold.
func TestTrackRequestsMigrationKeepsEveryRequest(t *testing.T) {
	dir := t.TempDir()
	raw, err := sql.Open("sqlite", filepath.Join(dir, File))
	if err != nil {
		t.Fatal(err)
	}
	for i, m := range migrations[:6] {
		if _, err := raw.Exec(m); err != nil {
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	if _, err := raw.Exec(`PRAGMA user_version = 6;
		INSERT INTO requests (album_id, title, artist, requester_sub, requester_name, state, created_at, artist_id)
			VALUES ('rg-1', 'OK Computer', 'Radiohead', 's', 'Sam', 'pending', 100, 'art-1');
		INSERT INTO requests (kind, album_id, title, artist, requester_sub, requester_name, state, decided_by_sub, decided_by_name,
			decided_at, created_at, source, link, track_count, target, available_notified, lidarr_result)
			VALUES ('playlist', 'playlist:deezer:9', 'Hits', 'Deezer', 's', 'Sam', 'approved', 'a', 'Ann', 300, 200, 'deezer', 'https://x', 40, '42', 1, 'added_unsearched');
		UPDATE lidarr SET url = 'http://lidarr:8686', api_key = 'secret' WHERE id = 1;`); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	d, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var title, artistID, target, items, result string
	var tracks int
	if err := d.QueryRow(`SELECT title, artist_id, items FROM requests WHERE album_id = 'rg-1' AND state = 'pending'`).Scan(&title, &artistID, &items); err != nil ||
		title != "OK Computer" || artistID != "art-1" || items != "" {
		t.Errorf("album request: %q %q %q, %v", title, artistID, items, err)
	}
	// Migration 8 keeps the result under its new name.
	if err := d.QueryRow(`SELECT target, result, track_count FROM requests WHERE kind = 'playlist'`).Scan(&target, &result, &tracks); err != nil ||
		target != "42" || result != "added_unsearched" || tracks != 40 {
		t.Errorf("playlist request: %q %q %d, %v", target, result, tracks, err)
	}
	// ...and drops what was Lidarr's, its API key with it.
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'lidarr'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("the lidarr table is still there: %d, %v", n, err)
	}
	if _, err := d.Exec(`SELECT available_notified FROM requests`); err == nil {
		t.Error("available_notified is still there")
	}
	if _, err := d.Exec(`SELECT lidarr_result FROM requests`); err == nil {
		t.Error("lidarr_result is still there under its old name")
	}
	if _, err := d.Exec(`INSERT INTO requests (kind, album_id, title, artist, requester_sub, requester_name, state, created_at, items)
		VALUES ('tracks', 'tracks:rg-1:ab', 'OK Computer', 'Radiohead', 's', 'Sam', 'pending', 400, '{}')`); err != nil {
		t.Errorf("a track request should now be allowed: %v", err)
	}
	if _, err := d.Exec(`INSERT INTO requests (album_id, title, artist, requester_sub, requester_name, state, created_at)
		VALUES ('rg-1', 'OK Computer', 'Radiohead', 't', 'Tom', 'pending', 500)`); err == nil {
		t.Error("a second pending request for one album must still be refused")
	}
	if _, err := d.Exec(`INSERT INTO requests (kind, album_id, title, artist, requester_sub, requester_name, state, created_at)
		VALUES ('song', 'x', 't', 'a', 's', 'S', 'pending', 1)`); err == nil {
		t.Error("an unknown kind must still be refused")
	}
}

func TestOpenCreatesAnOwnerOnlyDatabaseAndMigrates(t *testing.T) {
	d, dir := open(t)
	if info, _ := os.Stat(filepath.Join(dir, File)); info.Mode().Perm() != 0o600 {
		t.Errorf("database is %o, want 600: it holds the notification credentials", info.Mode().Perm())
	}
	if info, _ := os.Stat(dir); info.Mode().Perm() != 0o700 {
		t.Errorf("data dir is %o, want 700", info.Mode().Perm())
	}
	var v int
	d.QueryRow(`PRAGMA user_version`).Scan(&v)
	if v != len(migrations) {
		t.Errorf("schema version %d, want %d", v, len(migrations))
	}
	var mode string
	d.QueryRow(`PRAGMA journal_mode`).Scan(&mode)
	var fk int
	d.QueryRow(`PRAGMA foreign_keys`).Scan(&fk)
	if mode != "wal" || fk != 1 {
		t.Errorf("journal_mode=%q foreign_keys=%d, want wal and 1", mode, fk)
	}
}

func TestSidecarFilesAreOwnerOnlyToo(t *testing.T) {
	d, dir := open(t)
	d.Exec(`UPDATE ntfy SET token = 'secret' WHERE id = 1`) // leaves a -wal behind
	for _, suffix := range []string{"-wal", "-shm"} {
		if info, err := os.Stat(filepath.Join(dir, File+suffix)); err == nil && info.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s is %o: the write-ahead log holds the same secrets", suffix, info.Mode().Perm())
		}
	}
}

func TestReopeningKeepsDataAndDoesNotRemigrate(t *testing.T) {
	d, dir := open(t)
	d.Exec(`UPDATE ntfy SET url = 'https://ntfy.example' WHERE id = 1`)
	d.Close()
	again, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	var url string
	again.QueryRow(`SELECT url FROM ntfy`).Scan(&url)
	if url != "https://ntfy.example" {
		t.Errorf("url = %q after reopening", url)
	}
	var n int
	again.QueryRow(`SELECT COUNT(*) FROM ntfy`).Scan(&n)
	if n != 1 {
		t.Errorf("%d ntfy rows after reopening: the seed row must not be inserted twice", n)
	}
}

func TestADatabaseFromANewerSoulseerrIsRefused(t *testing.T) {
	d, dir := open(t)
	d.Exec(`PRAGMA user_version = 999`)
	d.Close()
	if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "newer soulseerr") {
		t.Errorf("err = %v, want a refusal", err)
	}
}

func TestACorruptFileIsAnErrorAndIsKept(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, File)
	junk := []byte("this is not a database, it is a long line of text that SQLite will not accept as a header\n")
	os.WriteFile(path, junk, 0o600)
	d, err := Open(dir)
	if err == nil {
		d.Close()
		t.Fatal("a file that is not a database must be an error")
	}
	if raw, _ := os.ReadFile(path); string(raw) != string(junk) {
		t.Error("the file was overwritten")
	}
}

func TestOnlyOneNtfyRowCanExist(t *testing.T) {
	d, _ := open(t)
	if _, err := d.Exec(`INSERT INTO ntfy (id) VALUES (2)`); err == nil {
		t.Error("a second connection row would make 'the' settings ambiguous")
	}
}

func TestBackupIsAConsistentOwnerOnlyCopy(t *testing.T) {
	d, dir := open(t)
	d.Exec(`UPDATE ntfy SET url = 'https://ntfy.example', token = 'k' WHERE id = 1`)
	dest := filepath.Join(dir, "backup", "soulseerr.db")
	if err := d.Backup(context.Background(), dest); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(dest); info.Mode().Perm() != 0o600 {
		t.Errorf("backup is %o, want 600", info.Mode().Perm())
	}
	if _, err := os.Stat(dest + ".tmp"); !os.IsNotExist(err) {
		t.Error("temp file left behind")
	}
	// The copy is a database in its own right, with the data in it.
	cp, err := sql.Open("sqlite", "file:"+dest+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer cp.Close()
	var url, key string
	if err := cp.QueryRow(`SELECT url, token FROM ntfy`).Scan(&url, &key); err != nil || url != "https://ntfy.example" || key != "k" {
		t.Errorf("backup holds %q %q: %v", url, key, err)
	}
	// A second run replaces the first.
	d.Exec(`UPDATE ntfy SET url = 'http://other:1' WHERE id = 1`)
	if err := d.Backup(context.Background(), dest); err != nil {
		t.Fatal(err)
	}
	cp2, _ := sql.Open("sqlite", "file:"+dest+"?mode=ro")
	defer cp2.Close()
	cp2.QueryRow(`SELECT url FROM ntfy`).Scan(&url)
	if url != "http://other:1" {
		t.Errorf("second backup holds %q", url)
	}
}

func TestBackupPathWithAQuoteIsNotAnInjection(t *testing.T) {
	d, dir := open(t)
	dest := filepath.Join(dir, "it's a backup.db")
	if err := d.Backup(context.Background(), dest); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dest); err != nil {
		t.Errorf("a path with a quote should just work: %v", err)
	}
	var n int
	d.QueryRow(`SELECT COUNT(*) FROM ntfy`).Scan(&n)
	if n != 1 {
		t.Error("the database was changed")
	}
}

func TestConcurrentReadsAndWritesDoNotFailWithLocked(t *testing.T) {
	d, _ := open(t)
	var wg sync.WaitGroup
	errs := make(chan error, 100)
	for i := 0; i < 25; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if _, err := d.Exec(`INSERT INTO users (sub, name, first_seen, last_seen) VALUES (?, 'n', 1, 1)`, fmt.Sprint("sub-", i)); err != nil {
				errs <- err
			}
		}()
		go func() {
			defer wg.Done()
			var n int
			if err := d.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	var n int
	d.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n)
	if n != 25 {
		t.Errorf("%d of 25 writes kept", n)
	}
}
