// Package storedb configures connections to Control's shared SQLite database.
package storedb

import (
	"database/sql"
	"strings"

	_ "modernc.org/sqlite"
)

// Open gives each store one connection at a time to the shared Control database.
// A canceled query can make database/sql discard that connection. Set the lock
// wait in the DSN so replacements also wait for other stores' writers.
func Open(dsn string) (*sql.DB, error) {
	separator := "?"
	if strings.Contains(dsn, "?") {
		separator = "&"
	}
	db, err := sql.Open("sqlite", dsn+separator+"_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}
