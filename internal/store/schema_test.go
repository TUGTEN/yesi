package store

import (
	"github.com/yesi-dev/yesi/internal/statedb"
	"path/filepath"
	"testing"
)

func TestInitVersionGuard(t *testing.T) {
	db, err := statedb.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(`PRAGMA user_version=99`); err != nil {
		t.Fatal(err)
	}
	if Init(db) == nil {
		t.Fatal("unsupported version accepted")
	}
	var v int
	if err = db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil || v != 99 {
		t.Fatalf("version changed: %d %v", v, err)
	}
}

func TestInitRejectsLegacyPrototype(t *testing.T) {
	db, err := statedb.Open(filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE jobs (id INTEGER PRIMARY KEY, semantic TEXT NOT NULL UNIQUE, state TEXT NOT NULL); PRAGMA user_version=1`)
	if err != nil {
		t.Fatal(err)
	}
	if Init(db) == nil {
		t.Fatal("legacy prototype accepted")
	}
	var count int
	if err = db.QueryRow(`SELECT count(*) FROM pragma_table_info('jobs') WHERE name='verified'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("schema was mutated %d %v", count, err)
	}
}
func TestInitAcceptsCurrentV1(t *testing.T) {
	db, err := statedb.Open(filepath.Join(t.TempDir(), "current.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = Init(db); err != nil {
		t.Fatal(err)
	}
	if err = Init(db); err != nil {
		t.Fatalf("reopen: %v", err)
	}
}

func TestInitRejectsPrototypeWithoutRetryState(t *testing.T) {
	db, err := statedb.Open(filepath.Join(t.TempDir(), "prototype.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE jobs (id INTEGER PRIMARY KEY, semantic TEXT NOT NULL, verified INTEGER NOT NULL DEFAULT 0); PRAGMA user_version=1`)
	if err != nil {
		t.Fatal(err)
	}
	if Init(db) == nil {
		t.Fatal("prototype without persisted retry columns accepted")
	}
}
