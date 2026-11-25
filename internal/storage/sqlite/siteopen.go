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
func OpenSiteDB(path string, busyTimeout time.Duration, synchronous string) (*sql.DB, error) {
	if synchronous == "" {
		synchronous = "NORMAL"
	}
	params := url.Values{}
	params.Add("_pragma", "journal_mode(WAL)")
	params.Add("_pragma", "foreign_keys(ON)")
	params.Add("_pragma", "busy_timeout("+strconv.FormatInt(busyTimeout.Milliseconds(), 10)+")")
	params.Add("_pragma", "synchronous("+strings.ToUpper(synchronous)+")")
	params.Add("_pragma", "temp_store(MEMORY)")
	params.Add("_pragma", "journal_size_limit(67108864)")
	params.Set("_txlock", "immediate")
	escaped := (&url.URL{Path: path}).EscapedPath()
	return sql.Open("sqlite", "file:"+escaped+"?"+params.Encode())
}
