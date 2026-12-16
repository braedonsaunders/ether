package store

import (
	"fmt"
	"unsafe"

	"modernc.org/libc"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
	"modernc.org/sqlite/pcache"
)

var (
	sqlitePageCache                          = pcache.New()
	nativePCache, installedPCache            sqlite3.Tsqlite3_pcache_methods2
	privatePCacheInit, privatePCacheShutdown uintptr
)

// configureSQLiteRuntime runs before any SQLite connection is opened. A
// private URI cache alone cannot avoid pcache1's global LRU in builds with
// SQLITE_ENABLE_MEMORY_MANAGEMENT, so use modernc's per-cache implementation.
func configureSQLiteRuntime() {
	tls := libc.NewTLS()
	defer tls.Close()
	args := tls.Alloc(16)
	defer tls.Free(16)

	setSQLiteConfig(tls, args, sqlite3.SQLITE_CONFIG_MEMSTATUS, int32(0))
	// SQLite allocates and owns this lookaside buffer on each connection.
	setSQLiteConfig(tls, args, sqlite3.SQLITE_CONFIG_LOOKASIDE, int32(1200), int32(128))

	// The pager still uses the native cache allocator for scratch space,
	// including during statement execution. Initialize its mutexes even
	// though all page fetches and evictions go through the private cache.
	setSQLiteConfig(tls, args, sqlite3.SQLITE_CONFIG_GETPCACHE2, uintptr(unsafe.Pointer(&nativePCache)))
	sqlite.MustRegisterPageCache(upgradePageCache{sqlitePageCache})
	setSQLiteConfig(tls, args, sqlite3.SQLITE_CONFIG_GETPCACHE2, uintptr(unsafe.Pointer(&installedPCache)))
	privatePCacheInit, privatePCacheShutdown = installedPCache.FxInit, installedPCache.FxShutdown

	// The pinned modernc driver uses ccgo function pointers. Use the same
	// function-value representation as its own page-cache trampolines.
	installedPCache.FxInit = *(*uintptr)(unsafe.Pointer(&struct {
		f func(*libc.TLS, uintptr) int32
	}{initSQLitePCache}))
	installedPCache.FxShutdown = *(*uintptr)(unsafe.Pointer(&struct{ f func(*libc.TLS, uintptr) }{shutdownSQLitePCache}))
	setSQLiteConfig(tls, args, sqlite3.SQLITE_CONFIG_PCACHE2, uintptr(unsafe.Pointer(&installedPCache)))
}

func setSQLiteConfig(tls *libc.TLS, args uintptr, op int32, values ...any) {
	if rc := sqlite3.Xsqlite3_config(tls, op, libc.VaList(args, values...)); rc != sqlite3.SQLITE_OK {
		panic(fmt.Sprintf("configure SQLite option %d: result %d", op, rc))
	}
}

func initSQLitePCache(tls *libc.TLS, arg uintptr) int32 {
	if rc := callPCacheInit(tls, nativePCache.FxInit, nativePCache.FpArg); rc != sqlite3.SQLITE_OK {
		return rc
	}
	rc := callPCacheInit(tls, privatePCacheInit, arg)
	if rc != sqlite3.SQLITE_OK {
		callPCacheShutdown(tls, nativePCache.FxShutdown, nativePCache.FpArg)
	}
	return rc
}

func shutdownSQLitePCache(tls *libc.TLS, arg uintptr) {
	callPCacheShutdown(tls, privatePCacheShutdown, arg)
	callPCacheShutdown(tls, nativePCache.FxShutdown, nativePCache.FpArg)
}

func callPCacheInit(tls *libc.TLS, callback, arg uintptr) int32 {
	return (*(*func(*libc.TLS, uintptr) int32)(unsafe.Pointer(&struct{ pc uintptr }{callback})))(tls, arg)
}

func callPCacheShutdown(tls *libc.TLS, callback, arg uintptr) {
	if callback != 0 {
		(*(*func(*libc.TLS, uintptr))(unsafe.Pointer(&struct{ pc uintptr }{callback})))(tls, arg)
	}
}
