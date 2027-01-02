package plex

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/homepublish"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestPlexCollectionTabSkipsUnpublishedProviderCollection(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	cfg := config.Catalog{HideFranchiseCollections: true}
	cat, err := catalog.New(db, nil, cfg, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	cols, err := collections.New(db, cat, nil, collections.WithCatalogConfig(func() config.Catalog { return cfg }))
	if err != nil {
		t.Fatal(err)
	}

	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	title := core.Title{Key: core.MovieKey(41), Title: "Fictional Film", Type: core.TypeMovie}
	exec(`INSERT INTO catalog_titles(key,type,tmdb_id,title,sort_title,released_ts,browsable)
		VALUES(?,'movie',41,'Fictional Film','fictional film',1600000000,1)`, title.Key)
	exec(`INSERT INTO collections_specs(id,spec_json,browse_type,browse_mode,last_built_at,build_hash,item_count)
		VALUES(1,?,'movie',1,1600000000,'fixture',1)`,
		`{"name":"Existing Set","mediaType":"movie","sources":[{"kind":"catalog"}],"refresh":"daily","browseInApps":true}`)
	exec("INSERT INTO collections_members(spec_id,pos,key) VALUES(1,0,?)", title.Key)

	kind := core.RowSourceInfo{Kind: "fixture-provider", Title: "Provider Set"}
	if err := cols.RegisterEtherRow(kind, func(ctx context.Context, viewer *core.User, _ core.RowSource, _ string, sp core.CollectionSpec) ([][]core.Title, error) {
		items, err := cols.FilterEtherRow(ctx, sp, viewer, time.Time{}, []core.Title{title})
		return [][]core.Title{items}, err
	}); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO collections_specs(id,spec_json,browse_type,browse_mode) VALUES(2,?,'movie',2)`,
		`{"name":"Provider Set","mediaType":"movie","sources":[{"kind":"ether-row:fixture-provider"}],
			"refresh":"live","browseInApps":true,"rules":[{"field":"watchProvider","op":"is","value":{"id":8,"region":"US"}}]}`)

	active := func(context.Context, int64) (*core.User, error) { return &ownerUser, nil }
	exp := experience.NewDirectService(experience.ServiceDeps{
		Active: active, Catalog: cat, Collections: cols, Franchises: cat, CollectionMemberCounts: cat.CollectionMemberCounts,
		Libraries:  []experience.Library{{ID: 1, Type: core.TypeMovie}},
		Visibility: experience.Visibility{SectionFor: func(core.MediaType) (int, bool) { return 1, true }},
	})
	f := newFixture(func(d *testServerDeps) { d.Experience = exp })
	t.Cleanup(func() { _ = f.srv.Close() })

	for _, phase := range []struct {
		name          string
		total, status int
	}{
		{"pending", 1, 200},
		{"published", 2, 200},
		{"database error", 0, 500},
	} {
		t.Run(phase.name, func(t *testing.T) {
			switch phase.name {
			case "published":
				sp, err := cols.GetSpec(ctx, "2")
				if err != nil {
					t.Fatal(err)
				}
				// Simulate the background worker publishing the result of
				// this exact rule, without contacting a provider.
				config, err := json.Marshal(struct {
					Media, Match, Region string
					Rules, Exclude       []core.CollectionRule
				}{sp.MediaType, sp.Match, "US", sp.Rules, sp.Exclude})
				if err != nil {
					t.Fatal(err)
				}
				output := struct {
					Fingerprint [32]byte
					Keys        map[core.RatingKey]bool
				}{sha256.Sum256(config), map[core.RatingKey]bool{title.Key: true}}
				if _, err := homepublish.Publish(ctx, db, "watch-providers-v1", "2:0", time.Now(), output); err != nil {
					t.Fatal(err)
				}
			case "database error":
				exec("ALTER TABLE home_published RENAME TO fixture_home_published")
				defer exec("ALTER TABLE fixture_home_published RENAME TO home_published")
				list := core.WithPublishedCollectionReads(ctx)
				_, _, err := cols.ListPage(list, &ownerUser, core.TypeMovie, 0, 30)
				var pg *pgconn.PgError
				if store.DialectOf(db) == store.Postgres && (!errors.As(err, &pg) || pg.Code != "42P01") {
					t.Errorf("publication query error = %v, want PostgreSQL undefined table", err)
				}
			}
			for _, mode := range []core.CollectionTabOrder{core.CollectionOrderExisting, core.CollectionOrderCustom} {
				if err := cols.SetCollectionTabOrder(ctx, mode, nil); err != nil {
					t.Fatal(err)
				}
				for _, size := range []int{0, 30} {
					target := fmt.Sprintf("/library/sections/1/collections?includeCollections=1&X-Plex-Container-Start=0&X-Plex-Container-Size=%d", size)
					rec := f.get(t, target, jsonAccept...)
					if rec.Code != phase.status {
						t.Errorf("%s, size %d: status = %d, want %d", mode, size, rec.Code, phase.status)
						continue
					}
					if rec.Code != 200 {
						continue
					}
					mc := decodeShelfContainer(t, rec.Body.Bytes())
					if mc.TotalSize == nil || *mc.TotalSize != phase.total || len(mc.Metadata) != min(size, phase.total) {
						t.Errorf("%s, size %d: wrong collection total or page: %s", mode, size, rec.Body.String())
					}
				}
			}
		})
	}
}
