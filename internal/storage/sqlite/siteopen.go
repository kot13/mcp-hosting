package sqlite

import (
	"database/sql"
	"net/url"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// OpenSiteDB opens a per-site database with the same pure-Go driver and pragma
// policy as the platform database. The driver import stays in this package so
// that only the storage layer depends on it (architecture invariant).
func OpenSiteDB(path string, busyTimeout time.Duration, synchronous string, quotaBytes int64) (*sql.DB, error) {
	if synchronous == "" {
		synchronous = "NORMAL"
	}
	params := url.Values{}
	params.Add("_pragma", "journal_mode(WAL)")
	params.Add("_pragma", "foreign_keys(ON)")
	params.Add("_pragma", "busy_timeout("+strconv.FormatInt(busyTimeout.Milliseconds(), 10)+")")
	params.Add("_pragma", "synchronous("+strings.ToUpper(synchronous)+")")
	params.Add("_pragma", "temp_store(MEMORY)")
	// Keep periodic checkpoints below the disk quota even on small sites.
	// SQLite counts WAL frames in pages and new databases use 4 KiB pages.
	walBudget := min(64<<20, quotaBytes/4)
	checkpointPages := min(1000, max(1, walBudget/4096))
	params.Add("_pragma", "wal_autocheckpoint("+strconv.FormatInt(checkpointPages, 10)+")")
	params.Add("_pragma", "journal_size_limit("+strconv.FormatInt(walBudget, 10)+")")
	params.Set("_txlock", "immediate")
	escaped := (&url.URL{Path: path}).EscapedPath()
	return sql.Open("sqlite", "file:"+escaped+"?"+params.Encode())
}

// OpenSiteDBReadOnly inspects an existing SQLite file without running DDL or
// changing the database configuration.
func OpenSiteDBReadOnly(path string) (*sql.DB, error) {
	escaped := (&url.URL{Path: path}).EscapedPath()
	return sql.Open("sqlite", "file:"+escaped+"?mode=ro")
}
