package main

import (
	"context"
	"fmt"
	"os"
	"time"

	_ "github.com/braedonsaunders/ether/internal/app"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func main() {
	ctx := context.Background()
	dir := os.Getenv("ETHER_REPRO_DIR")
	mode := os.Args[1]
	db, err := store.Open(ctx, dir)
	if err != nil {
		panic(err)
	}
	defer db.Close()
	{
		conn, err := db.Conn(ctx)
		if err != nil {
			panic(err)
		}
		var n int64
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_temp_master WHERE type='trigger'`).Scan(&n); err != nil {
			panic(err)
		}
		var marker int64
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_search_lexicon_done`).Scan(&marker); err != nil {
			panic(err)
		}
		fmt.Printf("after Open: temp triggers=%d done rows=%d\n", n, marker)
		conn.Close()
	}
	c, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		panic(err)
	}
	_ = c
	count := func(q string, args ...any) int64 {
		var n int64
		if err := db.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
			panic(err)
		}
		return n
	}
	{
		var conns []interface{ Close() error }
		_ = conns
		held := []any{}
		for i := 0; i < 8; i++ {
			conn, err := db.Conn(ctx)
			if err != nil {
				panic(err)
			}
			held = append(held, conn)
			var n int64
			if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_temp_master WHERE type='trigger'`).Scan(&n); err != nil {
				panic(err)
			}
			var t int64
			if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_temp_master WHERE type='table'`).Scan(&t); err != nil {
				panic(err)
			}
			fmt.Printf("conn %d temp triggers=%d temp tables=%d\n", i, n, t)
			if i == 0 {
				if _, err := conn.ExecContext(ctx, `CREATE TEMP TABLE repro_t1(x)`); err != nil {
					panic(err)
				}
				var t2 int64
				if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_temp_master WHERE type='table'`).Scan(&t2); err != nil {
					panic(err)
				}
				fmt.Printf("conn 0 after manual CREATE TEMP: temp tables=%d\n", t2)
			}
		}
		for _, h := range held {
			h.(interface{ Close() error }).Close()
		}
	}
	switch mode {
	case "seed":
		released := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
		for _, t := range []core.Title{
			{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Plain Movie", Released: released},
			{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Éclair", OriginalTitle: "L'Éclair", Released: released},
			{Key: core.MovieKey(3), Type: core.TypeMovie, Title: "Doomed Film", Released: released},
		} {
			if err := c.UpsertTitle(ctx, t, true); err != nil {
				panic(err)
			}
		}
		fmt.Printf("seed: postings(movie2)=%d postings(movie3)=%d pending=%d tempTriggers(name in sqlite_master)=%d funcRefsInSchema=%d\n",
			count(`SELECT COUNT(*) FROM catalog_search_postings WHERE key=?`, int64(core.MovieKey(2))),
			count(`SELECT COUNT(*) FROM catalog_search_postings WHERE key=?`, int64(core.MovieKey(3))),
			count(`SELECT COUNT(*) FROM catalog_search_lexicon_pending`),
			count(`SELECT COUNT(*) FROM sqlite_master WHERE type='trigger' AND name LIKE 'catalog_stored_lexicon%'`),
			count(`SELECT COUNT(*) FROM sqlite_master WHERE sql LIKE '%ether_lexeme%' OR sql LIKE '%ether_search_band%'`),
		)
	case "check":
		fmt.Printf("check: pending=%d zebraPostings=%d uberLexemes=%d doomedPostings=%d eclairLexemes=%d zebraLexemes=%d\n",
			count(`SELECT COUNT(*) FROM catalog_search_lexicon_pending`),
			count(`SELECT COUNT(*) FROM catalog_search_postings WHERE key=990001 AND gram='v:zebra'`),
			count(`SELECT COUNT(*) FROM catalog_search_lexemes WHERE key=? AND words LIKE 'uber%'`, int64(core.MovieKey(2))),
			count(`SELECT COUNT(*) FROM catalog_search_postings WHERE key=?`, int64(core.MovieKey(3))),
			count(`SELECT COUNT(*) FROM catalog_search_lexemes WHERE key=? AND words LIKE '%eclair%'`, int64(core.MovieKey(2))),
			count(`SELECT COUNT(*) FROM catalog_search_lexemes WHERE key=990001 AND words='zebra rollback'`),
		)
		// Raw SQL write through the app DB after reopen must maintain
		// postings synchronously (TEMP triggers on store connections).
		conn, err := db.Conn(ctx)
		if err != nil {
			panic(err)
		}
		var tempN int64
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_temp_master WHERE type='trigger' AND name='catalog_search_posting_title_impact'`).Scan(&tempN); err != nil {
			panic(err)
		}
		if _, err := conn.ExecContext(ctx, `UPDATE catalog_titles SET popularity=300, vote_count=60000 WHERE key=990001`); err != nil {
			panic(err)
		}
		var band, pend, done int64
		if err := conn.QueryRowContext(ctx, `SELECT band FROM catalog_search_postings WHERE key=990001 AND gram='v:zebra'`).Scan(&band); err != nil {
			panic(err)
		}
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_search_lexicon_pending`).Scan(&pend); err != nil {
			panic(err)
		}
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_search_lexicon_done`).Scan(&done); err != nil {
			panic(err)
		}
		fmt.Printf("check: raw-update impactTemp=%d band=%d pendingAfterRaw=%d doneAfterRaw=%d\n", tempN, band, pend, done)
		var impactSQL string
		if err := conn.QueryRowContext(ctx, `SELECT sql FROM sqlite_temp_master WHERE type='trigger' AND name='catalog_search_posting_title_impact'`).Scan(&impactSQL); err != nil {
			panic(err)
		}
		fmt.Printf("check: impact temp SQL:\n%s\n", impactSQL)
		var mainSQL string
		if err := conn.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type='trigger' AND name='catalog_search_posting_title_impact'`).Scan(&mainSQL); err != nil {
			panic(err)
		}
		fmt.Printf("check: impact main SQL:\n%s\n", mainSQL)
		conn.Close()
	}
}
