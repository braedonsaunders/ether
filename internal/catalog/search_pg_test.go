package catalog

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestTitleMatchPostgresUsesUnionForTrigrams(t *testing.T) {
	cond, args := titleMatchForDialect(store.Postgres, "", "gilded")
	if strings.Contains(cond, "EXISTS") {
		t.Fatalf("postgres >=3 rune titleMatch fell back to OR EXISTS: %s", cond)
	}
	if !strings.Contains(cond, "UNION") || !strings.Contains(cond, "ILIKE") {
		t.Fatalf("postgres >=3 rune titleMatch should use UNION + ILIKE: %s", cond)
	}
	if len(args) != 3 {
		t.Fatalf("got %d args, want 3", len(args))
	}

	shortCond, shortArgs := titleMatchForDialect(store.Postgres, "t.", "up")
	if !strings.Contains(shortCond, "EXISTS") || len(shortArgs) != 3 {
		t.Fatalf("postgres <3 rune titleMatch should keep EXISTS fallback: %s (%v)", shortCond, shortArgs)
	}
}

func TestSearchLiteralPostgresQueryAndWalkCount(t *testing.T) {
	q, args := searchLiteralPostgresQuery("gilded", "'season','episode'", "adult=0 AND ", "popularity", " AND 1=?", []any{1}, 2022, 5)
	if strings.Count(q, "UNION") != 1 || strings.Contains(q, "EXISTS") {
		t.Fatalf("unexpected postgres searchLiteral SQL: %s", q)
	}
	if strings.Count(q, "?") != len(args) {
		t.Fatalf("placeholder count %d != args %d", strings.Count(q, "?"), len(args))
	}

	qNoGate, argsNoGate := searchLiteralPostgresQuery("gilded", "'season','episode'", "", "popularity", "", nil, 0, 5)
	if strings.Count(qNoGate, "?") != len(argsNoGate) {
		t.Fatalf("no-gate placeholder count %d != args %d", strings.Count(qNoGate, "?"), len(argsNoGate))
	}

	cq, cargs := searchWalkCountQuery(store.Postgres, " AND adult=0", "", "%love%", nil, searchDenseMatches)
	if strings.Count(cq, "UNION") != 1 || strings.Contains(cq, "EXISTS") {
		t.Fatalf("unexpected postgres searchWalkCount SQL: %s", cq)
	}
	if strings.Count(cq, "?") != len(cargs) {
		t.Fatalf("count placeholder count %d != args %d", strings.Count(cq, "?"), len(cargs))
	}
}
