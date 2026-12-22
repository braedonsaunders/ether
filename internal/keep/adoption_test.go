package keep

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestAdoptionMigration(t *testing.T) {
	checkIndexAfterListening(t, 8, "keep_jobs_adopting")
	for _, name := range []string{"fresh", "upgrade"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			open := ctx
			if name == "upgrade" {
				open = store.WithMigrationCeiling(ctx, map[string]int{"keep": 6})
			}
			db := must(store.OpenMemory(open))
			defer db.Close()
			// Seed a running job using only columns available at keep/6.
			s := fixedStore(db)
			k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
			var id int64
			check(t, db.QueryRowContext(ctx, `INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,owner_node,lease_until,created_at,updated_at)
 VALUES(?,?,1,1,'add','running','a',?,?,?) RETURNING id`, k.ID, k.TitleKey, ms(testEpoch.Add(90*time.Second)), ms(testEpoch), ms(testEpoch)).Scan(&id))
			check(t, store.Migrate(ctx, db))
			j := must(s.Job(ctx, id))
			if j.Status != JobRunning || !j.FlagAt.IsZero() || j.WaitAccountFP != "" || j.SelectionStop != "" {
				t.Fatal(j)
			}
			var hash string
			check(t, db.QueryRowContext(ctx, "SELECT adopting_hash FROM keep_jobs WHERE id=?", j.ID).Scan(&hash))
			if hash != "" {
				t.Errorf("initial hash %q", hash)
			}
			query := "SELECT sql FROM sqlite_master WHERE name='keep_jobs_adopting'"
			if store.DialectOf(db) == store.Postgres {
				query = "SELECT indexdef FROM pg_indexes WHERE schemaname=current_schema() AND indexname='keep_jobs_adopting'"
			}
			var index string
			check(t, db.QueryRowContext(ctx, query).Scan(&index))
			if !strings.Contains(index, "(adopting_hash)") || !strings.Contains(index, "WHERE") || !strings.Contains(index, "'running'") {
				t.Errorf("index: %s", index)
			}
		})
	}
}

func noRemoval(context.Context, string, string, string) (bool, error) { return false, nil }

func TestAdoptionSettlement(t *testing.T) {
	for _, tc := range []struct {
		name, row, item, hash string
		created, bind         bool
	}{
		{"exact", "T1", "T1", hashA, false, true},
		{"created", "T1", "T1", hashA, true, true},
		{"no item", "", "T1", hashA, false, false},
		{"other item", "T1", "T2", hashA, false, false},
		{"other content", "T1", "T1", hashB, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db, clock := newTestStore(t)
			ctx := t.Context()
			j, d := openAdd(t, s, clock, 1)
			asJob(t, s, j, JobQueued, time.Time{})
			clock.db = d.ReadAt
			read := complete(clock.db, ItemUsable, tc.row)
			if tc.row == "" {
				read.Item, read.QueueID = ItemTransfer, "Q1"
			}
			claim := ownClaim(d, tc.row)
			claim.QueueID = read.QueueID
			out := must(s.SettleDispatch(ctx, leader, Settlement{DispatchID: d.ID, Reading: read, Claim: claim}, park))
			if out.Adopt != (tc.row != "") {
				t.Fatalf("handoff: %+v", out)
			}
			j = rerun(t, s, clock, j.ID)
			ref := ItemRef{ClaimID: d.ClaimID, ProviderID: d.ProviderID, CredentialFP: d.CredentialFP, InfoHash: tc.hash, ItemID: tc.item}
			check(t, s.ProtectAdoption(ctx, j, ref, noRemoval))
			p := pubFor(d, tc.item)
			p.Hold.ContentKey = tc.hash
			in := Settlement{DispatchID: d.ID, Publication: p, Reading: Reading{State: ReadAdoption, At: clock.db, Item: ItemUsable, ItemID: tc.item}}
			if tc.created {
				in.Claim = strongClaim(d, tc.item)
			}
			before := snapshot(t, db)
			got, err := s.SettleDispatch(ctx, inline(j), in, park)
			if !tc.bind {
				if err == nil || snapshot(t, db) != before {
					t.Errorf("refused adoption: %+v, %v", got, err)
				}
				return
			}
			check(t, err)
			if !got.Bound || got.Decision.Created != tc.created || got.Charged || must(s.Job(ctx, j.ID)).Adds != 1 {
				t.Errorf("adoption: %+v", got)
			}
			if !must(s.ItemProtected(ctx, ref)) || must(s.Job(ctx, j.ID)).Status != JobDone {
				t.Error("binding did not take over protection")
			}
			if _, open := openRow(t, db, d.ID); open {
				t.Error("dispatch still open")
			}
		})
	}
}

func TestAdoptionRejectsPublicDescriptorForPersistedPrivateDispatch(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	j := runningJob(t, s, clock, 915)
	req := dispatchFor(j, "acct", hashA)
	req.Private = true
	d := must(s.BeginDispatch(ctx, req))
	asJob(t, s, j, JobQueued, time.Time{})
	clock.db = d.ReadAt
	out := must(s.SettleDispatch(ctx, leader, Settlement{DispatchID: d.ID, Reading: complete(clock.db, ItemUsable, "T1"), Claim: ownClaim(d, "T1")}, park))
	if !out.Adopt {
		t.Fatalf("expected adoption handoff: %+v", out)
	}
	j = rerun(t, s, clock, j.ID)
	ref := ItemRef{ProviderID: d.ProviderID, CredentialFP: d.CredentialFP, InfoHash: d.ContentKey, ItemID: "T1"}
	check(t, s.ProtectAdoption(ctx, j, ref, noRemoval))
	pub := pubFor(d, "T1")
	pub.Hold.VaultKey = "public-twin"
	vaultRow(t, db, pub.Hold.VaultKey)
	in := Settlement{DispatchID: d.ID, Publication: pub, Reading: Reading{State: ReadAdoption, At: clock.db, Item: ItemUsable, ItemID: "T1"}}
	before := snapshot(t, db)
	if _, err := s.SettleDispatch(ctx, inline(j), in, park); !errors.Is(err, ErrStale) || snapshot(t, db) != before {
		t.Fatalf("public descriptor changed the binding or dispatch: %v", err)
	}
	must(db.ExecContext(ctx, `UPDATE vault_releases SET private=1 WHERE key=?`, pub.Hold.VaultKey))
	if got := must(s.SettleDispatch(ctx, inline(j), in, park)); !got.Bound {
		t.Fatalf("private descriptor could not bind: %+v", got)
	}
}

// An adoption reading that proves the job's own finished item unusable
// closes the add as failed: charged once, its release spent, nothing
// bound. Only the job's own inline settlement may record it, and only for
// the dispatch's item.
func TestAdoptionUnusable(t *testing.T) {
	for _, tc := range []struct {
		name, item string
		inline     bool
		closes     bool
		noClaim    bool
	}{
		{"own item", "T1", true, true, false},
		{"own item, no claim found", "T1", true, true, true},
		{"another item", "T2", true, false, false},
		{"not the job's own settlement", "T1", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db, clock := newTestStore(t)
			ctx := t.Context()
			j, d := openAdd(t, s, clock, 1)
			asJob(t, s, j, JobQueued, time.Time{})
			clock.db = d.ReadAt
			must(s.SettleDispatch(ctx, leader, Settlement{DispatchID: d.ID, Reading: complete(clock.db, ItemUsable, "T1"), Claim: ownClaim(d, "T1")}, park))
			j = rerun(t, s, clock, j.ID)
			adds := j.Adds
			in := Settlement{DispatchID: d.ID, Reading: Reading{State: ReadAdoption, At: clock.db, Item: ItemUnusable, ItemID: tc.item}, Claim: strongClaim(d, "T1")}
			if tc.noClaim {
				in.Claim = Claim{}
			}
			by := leader
			if tc.inline {
				by = inline(j)
			}
			before := snapshot(t, db)
			got, err := s.SettleDispatch(ctx, by, in, park)
			if !tc.closes {
				if err == nil || snapshot(t, db) != before {
					t.Fatalf("recorded: %+v, %v", got, err)
				}
				return
			}
			check(t, err)
			j = must(s.Job(ctx, j.ID))
			if got.Bound || got.Decision.Action != DispatchClose || lastOutcome(j.Attempts, d.ReleaseID, "") != "failed" || !Spent(j.Attempts, d.ReleaseID, "") || j.Adds != adds {
				t.Fatalf("unusable: %+v, outcome %q, job %+v", got, lastOutcome(j.Attempts, d.ReleaseID, ""), j)
			}
			if last := j.Attempts[len(j.Attempts)-1]; last.Content != d.ContentKey {
				t.Errorf("the attempt names content %q, want %q", last.Content, d.ContentKey)
			}
			if _, open := openRow(t, db, d.ID); open {
				t.Error("dispatch still open")
			}
		})
	}
}

// Even a removal by the creating claim must see the running job.
// The hash protects every copy until the job leaves the running state.
func TestAdoptionProtection(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx := t.Context()
	j := runningJob(t, s, clock, 1)
	ref := ItemRef{ProviderID: "rd-1", CredentialFP: "cred-acct", InfoHash: hashA, ItemID: "T1"}
	check(t, s.ProtectAdoption(ctx, j, ref, noRemoval))
	if !must(s.ItemProtected(ctx, ref)) {
		t.Error("unprotected without dispatch")
	}
	d := must(s.BeginDispatch(ctx, dispatchFor(j, "acct", hashA)))
	j.LeaseUntil = clock.db.Add(2 * time.Minute)
	j = must(s.UpdateJob(ctx, j))
	other := ref
	other.InfoHash = hashB
	if err := s.ProtectAdoption(ctx, j, other, noRemoval); !errors.Is(err, ErrStale) {
		t.Errorf("replaced a live reference: %v", err)
	}
	for _, tc := range []struct {
		name, provider, account, hash string
		want                          bool
	}{
		{"own claim", "rd-1", "cred-acct", strings.ToUpper(hashA), true},
		{"another account", "ad-1", "other", hashA, true},
		{"another hash", "rd-1", "cred-acct", hashB, false},
		{"unknown hash", "rd-1", "cred-acct", "", true},
	} {
		r := ref
		r.ProviderID, r.ClaimID, r.CredentialFP, r.InfoHash = tc.provider, d.ClaimID, tc.account, tc.hash
		if got := must(s.ItemProtected(ctx, r)); got != tc.want {
			t.Errorf("%s: protected=%v", tc.name, got)
		}
	}
	ref.ClaimID = d.ClaimID
	j = asJob(t, s, j, JobQueued, time.Time{})
	if !errors.Is(s.ProtectAdoption(ctx, j, ref, noRemoval), ErrStale) || must(s.ItemProtected(ctx, ref)) {
		t.Error("queued job still protects")
	}
	j.Status, j.OwnerNode, j.LeaseUntil = JobRunning, "a", clock.db.Add(time.Minute)
	j = must(s.UpdateJob(ctx, j))
	if must(s.ItemProtected(ctx, ref)) {
		t.Error("new run inherited protection")
	}
	check(t, s.ProtectAdoption(ctx, j, ref, noRemoval))
	clock.db = j.LeaseUntil.Add(time.Second)
	if !must(s.ItemProtected(ctx, ref)) || must(s.RequeueExpired(ctx)) != 1 || must(s.ItemProtected(ctx, ref)) {
		t.Fatal("protection must last until recovery")
	}
	j = must(s.Job(ctx, j.ID))
	j.Status, j.OwnerNode, j.LeaseUntil = JobRunning, "b", clock.db.Add(time.Minute)
	must(s.UpdateJob(ctx, j))
	if must(s.ItemProtected(ctx, ref)) {
		t.Error("another node inherited protection")
	}
}

// A second connection stands in for the removal. It commits its record
// before asking Keep, just as Keep must commit before asking RemovalStarted.
func TestAdoptionOrder(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.Postgres {
		db = must(store.Open(ctx, t.TempDir()))
		defer db.Close()
	}
	clock := &testClock{t: testEpoch, db: testEpoch}
	s := clock.store(db)
	conn := must(db.Conn(ctx))
	defer conn.Close()
	remover := *s
	remover.db = conn
	must(conn.ExecContext(ctx, "CREATE TABLE removals(item TEXT PRIMARY KEY)"))
	for i, tc := range []struct {
		name, hash      string
		started, failed bool
	}{
		{"reference first", hashA, false, false},
		{"removal first", hashB, true, false},
		{"read error", hashC, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := runningJob(t, s, clock, int64(i+1))
			d := must(s.BeginDispatch(ctx, dispatchFor(j, "acct", tc.hash)))
			ref := ItemRef{ClaimID: d.ClaimID, ProviderID: d.ProviderID, CredentialFP: d.CredentialFP, InfoHash: d.ContentKey, ItemID: tc.name}
			if tc.started {
				must(conn.ExecContext(ctx, "INSERT INTO removals VALUES(?)", ref.ItemID))
				if must(remover.ItemProtected(ctx, ref)) {
					t.Fatal("protected before adoption")
				}
			}
			read := func(ctx context.Context, account, item, hash string) (bool, error) {
				if account != ref.CredentialFP || item != ref.ItemID || hash != ref.InfoHash || !must(remover.ItemProtected(ctx, ref)) {
					t.Fatal("reference not visible before read")
				}
				if tc.failed {
					return false, errors.New("unreadable")
				}
				var started bool
				err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM removals WHERE item=?)", item).Scan(&started)
				return started, err
			}
			err := s.ProtectAdoption(ctx, j, ref, read)
			if (err != nil) != (tc.started || tc.failed) {
				t.Errorf("protection: %v", err)
			}
			if !must(remover.ItemProtected(ctx, ref)) {
				t.Error("missing reference")
			}
			asJob(t, s, j, JobQueued, time.Time{})
		})
	}
}
