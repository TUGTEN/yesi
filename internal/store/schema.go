// Package store owns the proposed v1 controller schema.
package store

import (
	"database/sql"
	"fmt"
	"github.com/yesi-dev/yesi/internal/contract"
)

// Init refuses unknown versions before changing the database.
func Init(db *sql.DB) error {
	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version != 0 && version != contract.StateVersion {
		return fmt.Errorf("unsupported state version")
	}
	if version == contract.StateVersion {
		// Earlier prototype v1 used a unique semantic job key and lacked verified.
		var verified, retryColumns, uniqueSemantic int
		if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info('jobs') WHERE name='verified'`).Scan(&verified); err != nil {
			return err
		}
		if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info('jobs') WHERE name IN ('retry_count','retry_at')`).Scan(&retryColumns); err != nil {
			return err
		}
		if err := db.QueryRow(`SELECT count(*) FROM pragma_index_list('jobs') AS i JOIN pragma_index_info(i.name) AS c WHERE i.[unique]=1 AND c.name='semantic'`).Scan(&uniqueSemantic); err != nil {
			return err
		}
		if verified != 1 || retryColumns != 2 || uniqueSemantic != 0 {
			return fmt.Errorf("unsupported prototype state schema")
		}
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`
 CREATE TABLE apps (slug TEXT PRIMARY KEY, repo_id INTEGER NOT NULL UNIQUE, installation INTEGER NOT NULL, name TEXT NOT NULL UNIQUE, staging_url TEXT NOT NULL, production_url TEXT NOT NULL, target TEXT NOT NULL, desired TEXT NOT NULL DEFAULT '');
 CREATE TABLE deliveries (id TEXT PRIMARY KEY, semantic TEXT NOT NULL, repo_id INTEGER NOT NULL);
 CREATE TABLE jobs (id INTEGER PRIMARY KEY AUTOINCREMENT, semantic TEXT NOT NULL, repo_id INTEGER NOT NULL, kind TEXT NOT NULL, ref TEXT NOT NULL, commit_sha TEXT NOT NULL, release_id INTEGER NOT NULL, tag TEXT NOT NULL, state TEXT NOT NULL, operation TEXT NOT NULL DEFAULT '', artifact TEXT NOT NULL DEFAULT '', location TEXT NOT NULL DEFAULT '', failure TEXT NOT NULL DEFAULT '', verified INTEGER NOT NULL DEFAULT 0, retry_count INTEGER NOT NULL DEFAULT 0, retry_at INTEGER NOT NULL DEFAULT 0);
 CREATE TABLE logs (id INTEGER PRIMARY KEY AUTOINCREMENT, slug TEXT NOT NULL, env TEXT NOT NULL, at TEXT NOT NULL, message TEXT NOT NULL);
 PRAGMA user_version=1;`)
	if err != nil {
		return err
	}
	return tx.Commit()
}
