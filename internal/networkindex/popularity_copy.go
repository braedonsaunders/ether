package networkindex

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/networkindex/drift"
	"github.com/braedonsaunders/ether/internal/store"
)

// A series' popularity stands once more in each library, list and server of each of its
// networks, about eight times on a large server, with an entry in every index. TMDB's
// popularities change every day. The title itself keeps the number, and a copy is left
// while it is near enough: it orders a network's page, and it finds candidates for a rule,
// whose true number the rule then reads from the title. Package drift says when a copy is
// written.

// copyMoved is the condition for writing a copy anew: from and to are the copy and the
// title's popularity, key the title's.
func copyMoved(d store.Dialect, from, to, key string) string {
	day := "CAST(strftime('%s','now') AS INTEGER)/86400"
	if d == store.Postgres {
		day = "floor(extract(epoch FROM now())/86400)::bigint"
	}
	off := "ABS(" + to + "-" + from + ")"
	return fmt.Sprintf("(%[1]s<>%[2]s AND ((%[1]s>0)<>(%[2]s>0) OR %[3]s>=%[4]g*%[1]s AND %[3]s>=%[5]g"+
		" OR (%[1]s>=%[6]g OR %[2]s>=%[6]g) AND %[3]s>=%[7]g*%[1]s AND %[3]s>=%[8]g"+
		" OR ((%[9]s%%%[10]d)+%[10]d)%%%[10]d=(%[11]s)%%%[10]d))",
		from, to, off, drift.Far, drift.Floor, drift.Shown, drift.ShownFar, drift.ShownFloor, key, drift.Cycle, day)
}

// copyTriggers replaces what version 1 did when a popularity changed. It is no fact any
// more (keptFacts). A library that asks for one still has to look again which networks
// have a series.
func copyTriggers(d store.Dialect) string {
	const watched = "EXISTS (SELECT 1 FROM network_index_rule_fields WHERE field='popularity')"
	const anyWatched = "EXISTS (SELECT 1 FROM network_index_rule_fields)"
	addField := insertRuleFacts(keptFacts, ruleFactMembers, "w.field=NEW.field")
	if d == store.Postgres {
		replace := func(name, body string) string {
			return strings.Replace(postgresTriggerFunction(name, body), "CREATE FUNCTION", "CREATE OR REPLACE FUNCTION", 1)
		}
		return replace("network_rank_update", "UPDATE network_index_members SET popularity=NEW.popularity,score=NEW.rating WHERE key=NEW.key"+
			" AND (score IS DISTINCT FROM NEW.rating OR "+copyMoved(d, "popularity", "NEW.popularity", "key")+");") +
			replace("network_rule_fact_popularity", "IF NEW.type='show' AND OLD.popularity IS DISTINCT FROM NEW.popularity AND "+watched+
				" THEN PERFORM network_presence_changed(); END IF;") +
			replace("network_rule_fact_watch_insert", addField+"PERFORM network_presence_changed();") +
			replace("network_rule_fact_member_insert", "IF "+anyWatched+" THEN "+insertRuleFacts(keptFacts, "changed m", "1=1")+" END IF;")
	}
	var out strings.Builder
	trigger := func(name, event, when, body string) {
		out.WriteString("DROP TRIGGER IF EXISTS " + name + ";CREATE TRIGGER " + name + " AFTER " + event)
		if when != "" {
			out.WriteString(" WHEN " + when)
		}
		out.WriteString(" BEGIN " + body + " END;")
	}
	trigger("network_member_popularity", "UPDATE OF popularity ON catalog_titles", "NOT "+titleBatchSQLite+
		" AND NEW.type='show' AND NOT ("+memberTitleChanged+") AND OLD.popularity IS NOT NEW.popularity",
		"UPDATE network_index_members SET popularity=NEW.popularity WHERE key=NEW.key AND "+copyMoved(d, "popularity", "NEW.popularity", "key")+";")
	trigger("network_rule_fact_popularity", "UPDATE OF popularity ON catalog_titles", "NEW.type='show' AND OLD.popularity IS NOT NEW.popularity"+
		" AND NOT "+titleBatchSQLite+" AND "+watched, sqliteMarkPresence+";")
	trigger("network_rule_fact_watch_insert", "INSERT ON network_index_rule_fields", "", addField+sqliteMarkPresence+";")
	trigger("network_rule_fact_member_insert", "INSERT ON network_index_members", "NOT "+membershipBatchActive+" AND "+anyWatched,
		insertRuleFacts(keptFacts, "(SELECT NEW.key AS key,NEW.scope AS scope,NEW.studio AS studio,NEW.eligible AS eligible,NEW.rating_rank AS rating_rank) m", "1=1"))
	return out.String()
}

// PruneFacts takes away the popularities that stood among the facts before version 7.
// Nothing reads or writes them any more.
func PruneFacts(ctx context.Context, db *sql.DB) (int64, error) {
	const old = " FROM network_index_rule_facts WHERE field='popularity'"
	return store.PruneBatchedIfAny(ctx, db, "SELECT 1"+old, nil, "DELETE FROM network_index_rule_facts WHERE ("+ruleFactColumns+") IN (SELECT "+ruleFactColumns+old+
		" ORDER BY "+ruleFactColumns+" LIMIT ?)")
}

func init() {
	store.Register("network_index", 7, copyTriggers(store.SQLite))
	store.RegisterDialect("network_index", 7, store.Postgres, copyTriggers(store.Postgres))
}
