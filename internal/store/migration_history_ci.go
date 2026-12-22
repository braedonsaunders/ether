//go:build migrationhistory

package store

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// MigrationRegistrationDigests fingerprints the raw SQL and the presence of
// Go apply and backfill callbacks for each component's published versions.
// The online planner can retire obsolete index statements without changing
// the published registration. This check therefore reads the registration
// before the planner applies any policy or splits it into turns.
func MigrationRegistrationDigests(through map[string]int) map[string]string {
	entries := make(map[string][]string, len(through))
	for _, m := range registered() {
		if m.version > through[m.component] {
			continue
		}
		entries[m.component] = append(entries[m.component], migrationRegistrationEntry(m, SQLite), migrationRegistrationEntry(m, Postgres))
	}
	digests := make(map[string]string, len(entries))
	for component, lines := range entries {
		slices.Sort(lines)
		digests[component] = fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(lines, "\n")+"\n")))
	}
	return digests
}

func migrationRegistrationEntry(m migration, dialect Dialect) string {
	script := m.sql
	if override, ok := m.overrides[dialect]; ok {
		script = override
	}
	apply, chunk := m.sqliteApply != nil, m.sqliteChunk != nil
	if dialect == Postgres {
		apply, chunk = m.pgApply != nil, m.pgChunk != nil
	}
	// A checkout's newline convention does not change the registration.
	raw, _ := json.Marshal(struct {
		SQL          string
		Apply, Chunk bool
	}{strings.TrimSpace(strings.ReplaceAll(script, "\r\n", "\n")), apply, chunk})
	return fmt.Sprintf("%s/%d %s %x", m.component, m.version, dialect, sha256.Sum256(raw))
}
