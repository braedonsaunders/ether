package identity_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestOwnerViewSessionKeepsItsFixedEnd(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	if _, err := db.ExecContext(ctx, `INSERT INTO auth_users(id,plex_id,created_at,updated_at) VALUES(1,123,0,0),(2,456,0,0)`); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(10000, 0)
	g, err := identity.NewGrants(db, members{db}, 24*time.Hour, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	token, err := g.IssueOwnerView(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = g.Resolve(ctx, "owner", token); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("viewer page session reached the console: %v", err)
	}
	for _, step := range []time.Duration{10 * time.Minute, 15 * time.Minute} {
		now = now.Add(step)
		if v, err := g.Resolve(ctx, "viewer-portal", token); err != nil || v.ID != 1 {
			t.Fatalf("after %s: %v %v", step, v, err)
		}
	}
	now = now.Add(6 * time.Minute)
	if _, err = g.Resolve(ctx, "viewer-portal", token); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("session outlived %s: %v", identity.OwnerViewTTL, err)
	}

	token, err = g.IssueOwnerView(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err = g.RevokeOwnerView(ctx, 2, token); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("revoked through another viewer: %v", err)
	}
	plain, err := g.Issue(ctx, 1, nil, "viewer-portal", core.Device{})
	if err != nil {
		t.Fatal(err)
	}
	if err = g.RevokeOwnerView(ctx, 1, plain); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("revoked the viewer's own session: %v", err)
	}
	if err = g.RevokeOwnerView(ctx, 1, token); err != nil {
		t.Fatal(err)
	}
	if _, err = g.Resolve(ctx, "viewer-portal", token); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("revoked session still works: %v", err)
	}
	if _, err = g.Resolve(ctx, "viewer-portal", plain); err != nil {
		t.Fatalf("viewer's own session ended: %v", err)
	}
}
