package app

import (
	"net/http"
	"testing"

	"github.com/braedonsaunders/ether/internal/debrid"
)

func TestKeepStartup(t *testing.T) {
	for _, key := range []string{"", "1"} {
		t.Run("gate="+key, func(t *testing.T) { testKeepStartup(t, key) })
	}
}

func testKeepStartup(t *testing.T, key string) {
	t.Setenv("ETHER_KEEP", key)
	ctx := t.Context()
	a, err := New(ctx, Options{DataDir: t.TempDir(), plextvHTTP: &http.Client{Transport: fakePlexTVTransport{}}})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	on := key == "1"
	started := false
	a.startKeep(ctx, func(func()) { started = true })
	if hooked := a.debrid.KeepProtectionInstalled(); hooked != on || started != on {
		t.Fatalf("hook installed %v, runner scheduled %v, want both %v", hooked, started, on)
	}
	if !on {
		return
	}
	r := a.keepRunner
	if r.Store == nil || r.Cluster != a.cluster || r.NewPass == nil || r.NewPass(r.Store) == nil || r.Reconcile == nil || r.Reconcile.Evidence == nil || r.Reconcile.Removals == nil {
		t.Fatal("missing Keep sources or reconciliation")
	}
	// Before any leader runs, a removal can name a queue entry as its item.
	_, err = a.db.ExecContext(ctx, `INSERT INTO keep_dispatches(dispatch_id,provider_id,provider_kind,account_fp,credential_fp,content_key,purpose,job_id,keep_id,title_key,claim_id,install_id,node,state,item_id,queue_id,authorized_at,read_at,updated_at)
 VALUES ('d','p','torbox','account','fp','content','new',1,1,1,'own','install','other','pending','item','queue',1,1,1)`)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id, claim string
		want      bool
	}{
		{"item", "other", true}, {"queue", "other", true}, {"item", "own", false}, {"unknown", "other", false},
	} {
		got, err := a.keepProtected(ctx, debrid.KeepRemoval{ProviderID: "p", ItemID: tc.id, ClaimID: tc.claim})
		if err != nil || got != tc.want {
			t.Errorf("%+v: protected=%v, err=%v", tc, got, err)
		}
	}
}
