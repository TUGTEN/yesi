package main

import (
	"database/sql"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"

	"github.com/mattn/go-sqlite3"
)

func TestMigrateForward(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "notes.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	base, err := migrations.ReadFile("migrations/001.sql")
	if err != nil {
		t.Fatal(err)
	}
	next, err := os.ReadFile("../../variants/002.sql")
	if err != nil {
		t.Fatal(err)
	}
	source := fstest.MapFS{"migrations/001.sql": {Data: base}}
	if err := migrate(db, source); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE notes SET body = 'existing note' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}

	source["migrations/002.sql"] = &fstest.MapFile{Data: next}
	for range 2 {
		if err := migrate(db, source); err != nil {
			t.Fatal(err)
		}
	}
	source["migrations/003.sql"] = &fstest.MapFile{
		Data: []byte(`UPDATE notes SET body = 'partial write'; INSERT INTO missing_table VALUES (1);`),
	}
	if err := migrate(db, source); err == nil {
		t.Fatal("invalid migration succeeded")
	}

	var body, category string
	if err := db.QueryRow(`SELECT body, category FROM notes WHERE id = 1`).Scan(&body, &category); err != nil || body != "existing note migrated" || category != "general" {
		t.Fatalf("unexpected migrated note: body=%q category=%q err=%v", body, category, err)
	}
	var applied, failed int
	if err := db.QueryRow(`SELECT count(*), count(CASE WHEN name = '003.sql' THEN 1 END) FROM schema_migrations`).Scan(&applied, &failed); err != nil || applied != 2 || failed != 0 {
		t.Fatalf("unexpected migration ledger: applied=%d failed=%d err=%v", applied, failed, err)
	}
}

func TestReadinessAndLogin(t *testing.T) {
	db, err := openDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := handler(db, "exact-commit", "secret", false)
	for _, tc := range []struct {
		path   string
		auth   bool
		status int
	}{{"/readyz", false, 200}, {"/version", false, 200}, {"/notes", false, 401}, {"/notes", true, 200}} {
		r := httptest.NewRequest("GET", tc.path, nil)
		if tc.auth {
			r.SetBasicAuth("fixture", "secret")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s missing no-store", tc.path)
		}
		if w.Code != tc.status {
			t.Fatalf("%s: %d", tc.path, w.Code)
		}
		if tc.path == "/readyz" && w.Header().Get("X-Yesi-Commit") != "exact-commit" {
			t.Fatal("commit mismatch")
		}
	}
}
func TestFixtureWriteRequiresOptInAndAuthentication(t *testing.T) {
	db, err := openDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, tc := range []struct {
		enabled, authenticated bool
		want                   int
	}{{false, true, 405}, {true, false, 401}, {true, true, 201}} {
		r := httptest.NewRequest("POST", "/notes", nil)
		if tc.authenticated {
			r.SetBasicAuth("fixture", "secret")
		}
		w := httptest.NewRecorder()
		handler(db, "test", "secret", tc.enabled).ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Fatalf("%+v: status %d", tc, w.Code)
		}
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM notes WHERE body = 'local recovery note'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("fixture rows: %d, %v", n, err)
	}
}
func TestOnlineBackupIncludesWAL(t *testing.T) {
	dir := t.TempDir()
	db, err := openDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("INSERT INTO notes(id,body) VALUES(2,'wal row')"); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(dir, "notes.db-wal")); err != nil || info.Size() == 0 {
		t.Fatalf("WAL not present: %v", err)
	}
	dst, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "backup.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	srcConn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer srcConn.Close()
	dstConn, err := dst.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer dstConn.Close()
	err = srcConn.Raw(func(s any) error {
		return dstConn.Raw(func(d any) error {
			b, e := d.(*sqlite3.SQLiteConn).Backup("main", s.(*sqlite3.SQLiteConn), "main")
			if e != nil {
				return e
			}
			defer b.Finish()
			_, e = b.Step(-1)
			return e
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	var body string
	if err = dstConn.QueryRowContext(t.Context(), "SELECT body FROM notes WHERE id=2").Scan(&body); err != nil || body != "wal row" {
		t.Fatalf("backup: %q %v", body, err)
	}
}
