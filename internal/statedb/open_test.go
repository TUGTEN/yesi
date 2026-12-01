package statedb

import (
	"path/filepath"
	"testing"
)

func TestOpenPrivateWAL(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "control ? test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for query, expected := range map[string]string{
		"PRAGMA journal_mode": "wal",
		"PRAGMA foreign_keys": "1",
		"PRAGMA synchronous":  "2",
	} {
		var actual string
		if err := db.QueryRow(query).Scan(&actual); err != nil || actual != expected {
			t.Fatalf("%s = %q, %v; want %q", query, actual, err, expected)
		}
	}
}
