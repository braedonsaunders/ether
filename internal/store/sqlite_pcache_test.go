package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"modernc.org/libc"
	"modernc.org/libc/sys/types"
	sqlite3 "modernc.org/sqlite/lib"
)

// anonymousRSS is the process's resident anonymous memory, which holds the
// page caches: they are allocated outside the Go heap.
func anonymousRSS(t testing.TB) int64 {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Skip("needs /proc/self/status")
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		var kb int64
		if n, _ := fmt.Sscanf(line, "RssAnon: %d kB", &kb); n == 1 {
			return kb << 10
		}
	}
	t.Skip("no RssAnon in /proc/self/status")
	return 0
}

// fillSQLitePCaches gives every cache pages keys first..first+pages-1 in
// turn and writes to each, as connections do that read at the same time.
func fillSQLitePCaches(tls *libc.TLS, caches []uintptr, first, pages uint32, pageSize int) {
	for key := first; key < first+pages; key++ {
		for _, handle := range caches {
			stub := fetchSQLitePCache(nil, handle, key, pcacheCreateForce)
			buf := libc.AtomicLoadPUintptr(stub + unsafe.Offsetof(sqlite3.Tsqlite3_pcache_page{}.FpBuf))
			libc.Xmemset(tls, buf, 1, types.Size_t(pageSize))
			unpinSQLitePCache(nil, handle, stub, 0)
		}
	}
}

// Connections fill their page caches side by side, and all but a few are
// closed once they have been idle. What the closed ones held must go back
// to the system: nearly all of it stayed resident while a few connections
// were left.
func TestSQLitePageCacheReturnsClosedCaches(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc/self/status")
	}
	const (
		connections = 16
		kept        = 3
		pageSize    = 4096
		pages       = 2048 // 8 MiB a connection
	)
	tls := libc.NewTLS()
	defer tls.Close()
	before := anonymousRSS(t)
	caches := make([]uintptr, connections)
	for i := range caches {
		caches[i] = createSQLitePCache(nil, pageSize, 256, 1)
		sizeSQLitePCache(nil, caches[i], pages)
	}
	fillSQLitePCaches(tls, caches, 1, pages, pageSize)
	filled := anonymousRSS(t) - before
	if filled < connections*pages*pageSize {
		t.Fatalf("the caches hold %d MiB resident, want at least their %d MiB of pages", filled>>20, connections*pages*pageSize>>20)
	}
	for _, handle := range caches[kept:] {
		destroySQLitePCache(nil, handle)
	}
	left := anonymousRSS(t) - before
	for _, handle := range caches[:kept] {
		destroySQLitePCache(nil, handle)
	}
	// The three that stayed hold 3/16 of it, and libc keeps a few MiB of
	// freed regions at hand. Half is far from either.
	if left > filled/2 {
		t.Fatalf("%d of %d connections closed, and %d MiB of their %d MiB of page cache stayed resident", connections-kept, connections, left>>20, filled>>20)
	}
}

// A cache that gives its pages up gives their blocks up, and a page that
// comes back is fresh.
func TestSQLitePageCacheShrinkReleasesBlocks(t *testing.T) {
	tls := libc.NewTLS()
	defer tls.Close()
	const pageSize, extraSize, pages = 4096, 256, 1000
	handle := createSQLitePCache(nil, pageSize, extraSize, 1)
	defer destroySQLitePCache(nil, handle)
	fillSQLitePCaches(tls, []uintptr{handle}, 1, pages, pageSize)
	c := sqlitePageCache.lookup(handle)
	if countSQLitePCache(nil, handle) != pages || len(c.blocks) < 2 {
		t.Fatalf("%d pages in %d blocks, want %d pages in several", countSQLitePCache(nil, handle), len(c.blocks), pages)
	}
	seen := map[uintptr]bool{}
	for _, p := range c.pages {
		for _, at := range []uintptr{p.buf, p.extra, p.stub} {
			if seen[at] {
				t.Fatalf("two pages share memory at %#x", at)
			}
			seen[at] = true
		}
		libc.Xmemset(tls, p.extra, 0xff, extraSize)
	}
	shrinkSQLitePCache(nil, handle)
	if n := countSQLitePCache(nil, handle); n != 0 {
		t.Fatalf("%d pages after a shrink, want none", n)
	}
	if len(c.blocks) > 1 {
		t.Fatalf("an empty cache keeps %d blocks, want at most the spare one", len(c.blocks))
	}
	stub := fetchSQLitePCache(nil, handle, 7, pcacheCreateForce)
	extra := libc.AtomicLoadPUintptr(stub + unsafe.Offsetof(sqlite3.Tsqlite3_pcache_page{}.FpExtra))
	for i, b := range libc.GoBytes(extra, extraSize) {
		if b != 0 {
			t.Fatalf("the extra space of a new page is not zero at byte %d", i)
		}
	}
	unpinSQLitePCache(nil, handle, stub, 0)
}

// A full cache exchanges a page for every one it reads.
func BenchmarkSQLitePageCacheExchange(b *testing.B) {
	const pageSize, pages = 4096, 2048
	handle := createSQLitePCache(nil, pageSize, 256, 1)
	defer destroySQLitePCache(nil, handle)
	sizeSQLitePCache(nil, handle, pages)
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		stub := fetchSQLitePCache(nil, handle, uint32(i+1), pcacheCreateForce)
		unpinSQLitePCache(nil, handle, stub, 0)
	}
}

// A connection opens, reads a few thousand pages and closes.
func BenchmarkSQLitePageCacheFillAndClose(b *testing.B) {
	const pageSize, pages = 4096, 4096
	for b.Loop() {
		handle := createSQLitePCache(nil, pageSize, 256, 1)
		sizeSQLitePCache(nil, handle, pages)
		for key := uint32(1); key <= pages; key++ {
			unpinSQLitePCache(nil, handle, fetchSQLitePCache(nil, handle, key, pcacheCreateForce), 0)
		}
		destroySQLitePCache(nil, handle)
	}
}

// Sorting and grouping make a short-lived cache for each temporary table.
func BenchmarkSQLiteTemporaryTables(b *testing.B) {
	ctx := context.Background()
	db, err := sql.Open("sqlite-cached", "file::memory:?cache=private")
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, `CREATE TABLE t (n INTEGER PRIMARY KEY, g INTEGER, s TEXT);
WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM c WHERE n<5000)
INSERT INTO t SELECT n, n%97, printf('%08d', (n*7919)%5000) FROM c`); err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT DISTINCT s FROM t UNION SELECT g FROM t GROUP BY g ORDER BY 1)`).Scan(&n); err != nil {
			b.Fatal(err)
		}
	}
}
