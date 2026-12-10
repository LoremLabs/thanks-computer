package dataset

import (
	"database/sql"
	"sync"
)

// HasFTS5 reports whether the SQLite in this binary was compiled with its
// full-text extension. mattn/go-sqlite3 leaves FTS5 out unless the build
// carries `-tags sqlite_fts5` (the Makefile and the release build pass it); a
// binary built without the tag opens datasets but fails every MATCH query
// with "no such module: fts5".
var HasFTS5 = sync.OnceValue(func() bool {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		return false
	}
	defer db.Close()
	var on bool
	if err := db.QueryRow(`SELECT sqlite_compileoption_used('ENABLE_FTS5')`).Scan(&on); err != nil {
		return false
	}
	return on
})
