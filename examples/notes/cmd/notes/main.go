package main

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	_ "github.com/mattn/go-sqlite3"
)

//go:embed migrations/*.sql
var migrations embed.FS

func openDB(dir string) (*sql.DB, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite3", filepath.Join(dir, "notes.db")+"?_journal_mode=WAL&_busy_timeout=5000")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err = migrate(db, migrations); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}
func migrate(db *sql.DB, source fs.FS) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (name TEXT PRIMARY KEY)`); err != nil {
		return err
	}
	entries, err := fs.ReadDir(source, "migrations")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		var n int
		if err = tx.QueryRow(`SELECT count(*) FROM schema_migrations WHERE name = ?`, entry.Name()).Scan(&n); err != nil {
			return err
		}
		if n != 0 {
			continue
		}
		b, e := fs.ReadFile(source, "migrations/"+entry.Name())
		if e != nil {
			return e
		}
		if _, err = tx.Exec(string(b)); err != nil {
			return fmt.Errorf("migration %s: %w", entry.Name(), err)
		}
		if _, err = tx.Exec(`INSERT INTO schema_migrations(name) VALUES (?)`, entry.Name()); err != nil {
			return err
		}
	}
	return tx.Commit()
}
func handler(db *sql.DB, commit, password string, fixtureWrite bool) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if err := db.PingContext(r.Context()); err != nil {
			http.Error(w, "not ready", 503)
			return
		}
		w.Header().Set("X-Yesi-Commit", commit)
		w.WriteHeader(200)
	})
	version := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"commit": commit})
	}
	mux.HandleFunc("GET /{$}", version)
	mux.HandleFunc("GET /version", version)
	mux.HandleFunc("/notes", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		u, p, ok := r.BasicAuth()
		if !ok || u != "fixture" || subtle.ConstantTimeCompare([]byte(p), []byte(password)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="fixture"`)
			http.Error(w, "unauthorized", 401)
			return
		}
		if r.Method == http.MethodPost && fixtureWrite {
			// This fixture can create only the fixed acceptance-test record.
			if r.ContentLength != 0 {
				http.Error(w, "unexpected request body", http.StatusBadRequest)
				return
			}
			if _, err := db.ExecContext(r.Context(), "INSERT INTO notes(body) VALUES (?)", "local recovery note"); err != nil {
				http.Error(w, "database error", http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusCreated)
			return
		}
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		rows, err := db.QueryContext(r.Context(), "SELECT body FROM notes ORDER BY id")
		if err != nil {
			http.Error(w, "database error", 500)
			return
		}
		defer rows.Close()
		var notes []string
		for rows.Next() {
			var body string
			if err := rows.Scan(&body); err != nil {
				http.Error(w, "database error", 500)
				return
			}
			notes = append(notes, body)
		}
		if rows.Err() != nil {
			http.Error(w, "database error", 500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(notes)
	})
	return mux
}
func run(ctx context.Context) error {
	addr, dir, commit, password := os.Getenv("LISTEN_ADDR"), os.Getenv("DATA_DIR"), os.Getenv("YESI_COMMIT"), os.Getenv("YESI_FIXTURE_PASSWORD")
	if addr == "" || dir == "" || commit == "" || password == "" {
		return fmt.Errorf("LISTEN_ADDR, DATA_DIR, YESI_COMMIT and YESI_FIXTURE_PASSWORD required")
	}
	fixtureWrite := os.Getenv("YESI_FIXTURE_WRITE") == "1"
	if fixtureWrite {
		host, _, err := net.SplitHostPort(addr)
		if err != nil || !net.ParseIP(host).IsLoopback() {
			return fmt.Errorf("fixture writes require an explicit loopback address")
		}
	}
	db, err := openDB(dir)
	if err != nil {
		return err
	}
	defer db.Close()
	network := "tcp"
	if strings.HasPrefix(addr, "unix:") {
		network = "unix"
		addr = strings.TrimPrefix(addr, "unix:")
		if !filepath.IsAbs(addr) {
			return fmt.Errorf("unix socket path must be absolute")
		}
	}
	l, err := net.Listen(network, addr)
	if err != nil {
		return err
	}
	defer l.Close()
	srv := &http.Server{Handler: handler(db, commit, password, fixtureWrite)}
	go func() { <-ctx.Done(); srv.Close() }()
	err = srv.Serve(l)
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}
func main() {
	if err := run(context.Background()); err != nil {
		log.Fatal(err)
	}
}
