package logcategory

import (
	"slices"
	"testing"
)

func TestEveryTableNameLandsInItsBucket(t *testing.T) {
	seen := map[string]Category{}
	for _, row := range table {
		if row.category == Other || !slices.Contains(All, row.category) {
			t.Fatalf("table row with category %q", row.category)
		}
		for _, n := range row.names {
			if prev, dup := seen[n]; dup {
				t.Fatalf("%q listed under both %s and %s", n, prev, row.category)
			}
			seen[n] = row.category
			// As a component attribute.
			if got := Of("something happened", map[string]string{"component": n}); got != row.category {
				t.Errorf("component=%s: got %s, want %s", n, got, row.category)
			}
			// As a "name: …" message prefix.
			if !broad[n] {
				if got := Of(n+": something happened", nil); got != row.category {
					t.Errorf("prefix %q: got %s, want %s", n, got, row.category)
				}
			}
		}
	}
}

func TestRecordsFromEachBucket(t *testing.T) {
	type attrs = map[string]string
	for _, tc := range []struct {
		msg   string
		attrs attrs
		want  Category
	}{
		// Server.
		{"store: applying migration", attrs{"component": "catalog", "version": "12"}, Server},
		{"failed to open database", nil, Server},
		{"updater: download failed", nil, Server},
		{"cluster: peer lost", nil, Server},
		{"admin: request", attrs{"component": "admin", "route": "/api/logs", "status": "200"}, Server},
		{"admin: save config", attrs{"component": "admin"}, Server},
		// Playback.
		{"in-progress pin skipped: pin share of cache budget full", attrs{"component": "playback", "release": "Some.Movie.2160p", "bytes": "669509521"}, Playback},
		{"release failed to open", attrs{"component": "playback", "session": "abc"}, Playback},
		{"throttle: restarting ffmpeg", nil, Playback},
		{"segment late", attrs{"component": "transcode"}, Playback},
		{"trying next candidate", attrs{"session": "s1", "release": "x"}, Playback},
		// Sources.
		{"usenet: connection pool ready", nil, Sources},
		{"indexer search failed", attrs{"component": "newznab"}, Sources},
		{"grab failed", attrs{"indexer": "nzbgeek"}, Sources},
		{"debrid: cache check failed", nil, Sources},
		// Apps, and an app's playback record going to Playback.
		{"frontend response", attrs{"frontend": "jellyfin", "route": "/Items", "status": "500"}, Apps},
		{"request", attrs{"frontend": "emby", "method": "GET"}, Apps},
		{"plex: device registered", nil, Apps},
		{"failed to start transcode for movie", attrs{"frontend": "plex"}, Playback},
		{"playback info timing", attrs{"frontend": "jellyfin"}, Playback},
		{"stream ended early", attrs{"component": "plex"}, Playback},
		// Library.
		{"catalog: refresh failed", nil, Library},
		{"poster render failed", attrs{"component": "artwork"}, Library},
		{"admin: collections API", attrs{"component": "admin"}, Library},
		{"tmdb lookup failed", nil, Library},
		// Live TV.
		{"guide refresh failed", attrs{"component": "livetv"}, LiveTV},
		{"iptv playlist unreachable", nil, LiveTV},
		// Plugins.
		{"plugins: install failed", nil, Plugins},
		{"call failed", attrs{"plugin": "books"}, Plugins},
		{"tool call failed", attrs{"component": "llm"}, Plugins},
		// Accounts.
		{"auth: token rejected", nil, Accounts},
		{"refresh viewers error", attrs{"component": "admin"}, Accounts},
		// Notifications & flows.
		{"flows: run failed", nil, Notifications},
		{"delivery failed", attrs{"component": "notifications"}, Notifications},
		// Other.
		{"something odd", nil, Other},
		{"mystery", attrs{"component": "brand-new-thing"}, Other},
		{"http://example.invalid: odd", nil, Other},
	} {
		if got := Of(tc.msg, tc.attrs); got != tc.want {
			t.Errorf("Of(%q, %v) = %s, want %s", tc.msg, tc.attrs, got, tc.want)
		}
	}
}

func TestPrefixOutranksComponentAndFamiliesFallBack(t *testing.T) {
	// The message prefix names the subsystem speaking even when the
	// component attribute describes what it is working on.
	if got := Of("store: applied migration", map[string]string{"component": "playback"}); got != Server {
		t.Fatalf("prefix should win: %s", got)
	}
	// An unknown prefix falls through to the component.
	if got := Of("weird: thing", map[string]string{"component": "usenet"}); got != Sources {
		t.Fatalf("component fallback: %s", got)
	}
	// A new component in a known family lands with the family.
	if got := Of("loaded", map[string]string{"component": "plugins-newthing"}); got != Plugins {
		t.Fatalf("family fallback: %s", got)
	}
	// Prefixes and components are case-insensitive.
	if got := Of("UDF: ICB resolve failed", nil); got != Playback {
		t.Fatalf("case: %s", got)
	}
}

func TestParse(t *testing.T) {
	for _, c := range All {
		if got, ok := Parse(" " + string(c) + " "); !ok || got != c {
			t.Fatalf("Parse(%q) = %q, %v", c, got, ok)
		}
	}
	if got, ok := Parse("LiveTV"); !ok || got != LiveTV {
		t.Fatalf("case-insensitive: %q %v", got, ok)
	}
	if _, ok := Parse("nope"); ok {
		t.Fatal("unknown category parsed")
	}
}
