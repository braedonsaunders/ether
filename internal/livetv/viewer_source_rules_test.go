package livetv

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/store"
)

// viewerProvider answers for every public address a viewer source names.
type viewerProvider struct {
	reads  atomic.Int32
	budget atomic.Int64 // how long the last read had left
}

const viewerProviderURL = "http://192.0.2.1" // a documentation address

func (p *viewerProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.reads.Add(1)
	_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXTINF:-1 group-title=\"News\",One\n%[1]s/live/1.ts\n#EXTINF:-1 group-title=\"News\",Two\n%[1]s/live/2.ts\n", viewerProviderURL)
}

type budgetTransport struct {
	base http.RoundTripper
	p    *viewerProvider
}

func (t budgetTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if at, ok := r.Context().Deadline(); ok {
		t.p.budget.Store(int64(time.Until(at)))
	}
	return t.base.RoundTrip(r)
}

func (t budgetTransport) CloseIdleConnections() {}

// useViewerProvider sends the guarded client's checked connections to h. The
// address checks before each connection stay as they are.
func useViewerProvider(t *testing.T, s *Service, p *viewerProvider, h http.Handler) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	at, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	guard := &safefetch.Guard{
		LookupIP: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("192.0.2.1")}, nil
		},
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, at.Host)
		},
	}
	client := guard.Client(&http.Client{Transport: &http.Transport{DisableKeepAlives: true}})
	client.Transport = budgetTransport{base: client.Transport, p: p}
	s.pluginStreamClient = client
}

func viewerSourceService(t *testing.T, o Options) (*Service, *viewerProvider) {
	t.Helper()
	if o.ViewerSources == nil {
		o.ViewerSources = func() bool { return true }
	}
	s, p := testService(t, o), &viewerProvider{}
	useViewerProvider(t, s, p, p)
	return s, p
}

func addViewerSource(t *testing.T, s *Service, viewerID int64) ViewerSourceView {
	t.Helper()
	v, err := s.SaveViewerSource(t.Context(), viewerID, ViewerSourceInput{Name: "Mine", PlaylistURL: viewerProviderURL + "/list.m3u"})
	if err != nil {
		t.Fatal(err)
	}
	if v.ChannelCount != 2 {
		t.Fatalf("source has %d channels, want 2", v.ChannelCount)
	}
	return v
}

func countRows(t *testing.T, s *Service, q string, args ...any) (n int) {
	t.Helper()
	if err := s.o.DB.QueryRowContext(t.Context(), q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// ownChannels lists the viewer's own channels as their apps show them.
func ownChannels(t *testing.T, s *Service, viewerID int64) []string {
	t.Helper()
	cs, err := s.AllowedChannels(t.Context(), &core.User{ID: viewerID})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, c := range cs {
		if c.Viewer != 0 {
			out = append(out, c.Name)
		}
	}
	slices.Sort(out)
	return out
}

func TestAPublicListMayNotLeadInside(t *testing.T) {
	for _, inside := range []string{"http://127.0.0.1", "http://10.0.0.1", "http://[::1]", "http://169.254.169.254"} {
		s, p := viewerSourceService(t, Options{})
		var asked, reached atomic.Int32
		useViewerProvider(t, s, p, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/inside.m3u" {
				reached.Add(1)
				p.ServeHTTP(w, r)
				return
			}
			asked.Add(1)
			http.Redirect(w, r, inside+"/inside.m3u", http.StatusFound)
		}))
		_, err := s.SaveViewerSource(t.Context(), 7, ViewerSourceInput{Name: "Mine", PlaylistURL: viewerProviderURL + "/list.m3u"})
		if err == nil {
			t.Fatalf("a public list that leads to %s was saved", inside)
		}
		if asked.Load() == 0 {
			t.Fatalf("%s: the public address was never read: %v", inside, err)
		}
		if reached.Load() != 0 {
			t.Fatalf("a redirect reached %s", inside)
		}
		if _, err := s.ViewerSource(t.Context(), 7); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("%s: a source was stored: %v", inside, err)
		}
	}
}

func changeViewer(t *testing.T, s *Service, fromID, intoID int64, change func(context.Context, *sql.Tx) error) {
	t.Helper()
	ctx := t.Context()
	release, err := s.FenceViewerSources(ctx, fromID, intoID)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := change(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	s.ViewerSourcesChanged(ctx, fromID)
	release(true)
}

func TestAViewersSourceLeavesWithThem(t *testing.T) {
	s, _ := viewerSourceService(t, Options{})
	saveAccessChannels(t, s, "public")
	gone, stays := addViewerSource(t, s, 7), addViewerSource(t, s, 8)
	changeViewer(t, s, 7, 0, func(ctx context.Context, tx *sql.Tx) error { return store.PurgeViewer(ctx, tx, 7) })
	for _, q := range []string{
		`SELECT COUNT(*) FROM livetv_sources WHERE id=?`,
		`SELECT COUNT(*) FROM livetv_numbers WHERE source_id=?`,
		`SELECT COUNT(*) FROM livetv_channels WHERE CAST(data AS TEXT) LIKE '%'||?||'%'`,
	} {
		if n := countRows(t, s, q, gone.ID); n != 0 {
			t.Errorf("%s: %d rows left", q, n)
		}
	}
	// The cleanup of the guide holds the lease for a moment.
	for deadline := time.Now().Add(10 * time.Second); countRows(t, s, `SELECT COUNT(*) FROM livetv_refresh_leases WHERE id=?`, gone.ID) != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the removed source's lease stays")
		}
	}
	if got := ownChannels(t, s, 7); len(got) != 0 {
		t.Errorf("the removed viewer still has %v", got)
	}
	if got := ownChannels(t, s, 8); len(got) != 2 {
		t.Errorf("another viewer kept %v", got)
	}
	if _, err := s.ViewerSource(t.Context(), 8); err != nil || stays.ID == "" {
		t.Errorf("another viewer's source: %v", err)
	}
	if got := visibleChannels(t, s, &core.User{ID: 9}); !slices.Equal(got, []string{"public"}) {
		t.Errorf("the owner's lineup is %v", got)
	}
}

func TestAMergedViewerBringsTheirSource(t *testing.T) {
	s, _ := viewerSourceService(t, Options{})
	moved, other := addViewerSource(t, s, 7), addViewerSource(t, s, 8)
	merge := func(from, into int64) {
		t.Helper()
		changeViewer(t, s, from, into, func(ctx context.Context, tx *sql.Tx) error {
			if err := store.MergeViewer(ctx, tx, from, into); err != nil {
				return err
			}
			return store.PurgeViewer(ctx, tx, from) // as auth does
		})
	}
	merge(7, 9)
	if v, err := s.ViewerSource(t.Context(), 9); err != nil || v.ID != moved.ID {
		t.Fatalf("the source did not move: %+v, %v", v, err)
	}
	if got := ownChannels(t, s, 9); !slices.Equal(got, []string{"One", "Two"}) {
		t.Fatalf("the viewer who stayed sees %v", got)
	}
	// One viewer has one source: the one they already had wins.
	merge(8, 9)
	if v, err := s.ViewerSource(t.Context(), 9); err != nil || v.ID != moved.ID {
		t.Fatalf("their own source was replaced: %+v, %v", v, err)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM livetv_sources WHERE id=?`, other.ID); n != 0 {
		t.Fatal("the second source stayed behind")
	}
	if got := ownChannels(t, s, 9); len(got) != 2 {
		t.Fatalf("after the second merge they see %v", got)
	}
}

func TestARunningLoadEndsBeforeItsViewerGoes(t *testing.T) {
	wait := ownerEditLeaseWait
	ownerEditLeaseWait = 0
	t.Cleanup(func() { ownerEditLeaseWait = wait })
	s, _ := viewerSourceService(t, Options{})
	src := addViewerSource(t, s, 7)
	release, err := s.acquireRefresh(t.Context(), src.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.FenceViewerSources(t.Context(), 7, 0); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("the viewer could go during a load: %v", err)
	}
	release()
	done, err := s.FenceViewerSources(t.Context(), 7, 0)
	if err != nil {
		t.Fatal(err)
	}
	done(false)
	s.o.ViewerExists = func(context.Context, int64) (bool, error) { return false, nil }
	if _, err := s.SaveViewerSource(t.Context(), 8, ViewerSourceInput{Name: "Mine", PlaylistURL: viewerProviderURL + "/list.m3u"}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("a removed viewer saved a source: %v", err)
	}
}

func TestAKidsAccountHasNoSourceOfItsOwn(t *testing.T) {
	var kid atomic.Bool
	s, p := viewerSourceService(t, Options{KidViewer: func(id int64) bool { return id == 7 && kid.Load() }})
	src := addViewerSource(t, s, 7)
	child := &core.User{ID: 7}
	if !s.VisibleTo(t.Context(), child) || len(ownChannels(t, s, 7)) != 2 {
		t.Fatal("the viewer does not see their channels")
	}
	kid.Store(true)
	if got := ownChannels(t, s, 7); len(got) != 0 {
		t.Errorf("a Kids account sees %v", got)
	}
	if s.VisibleTo(t.Context(), child) {
		t.Error("Live TV is offered to a Kids account for its own channels")
	}
	if srcs, err := s.loadScheduledSources(t.Context()); err != nil || len(srcs) != 0 {
		t.Errorf("a Kids account's source is scheduled: %v, %v", srcs, err)
	}
	before := p.reads.Load()
	if _, err := s.RefreshSource(t.Context(), src.ID); !errors.Is(err, core.ErrNotAvailable) {
		t.Errorf("refresh: %v", err)
	}
	if _, err := s.SaveViewerSource(t.Context(), 7, ViewerSourceInput{Name: "New", PlaylistURL: viewerProviderURL + "/new.m3u"}); !errors.Is(err, errKidViewerSource) {
		t.Errorf("save: %v", err)
	}
	if _, err := s.RefreshViewerSource(t.Context(), 7); !errors.Is(err, errKidViewerSource) {
		t.Errorf("their refresh: %v", err)
	}
	if got := p.reads.Load(); got != before {
		t.Errorf("the provider was read %d more times", got-before)
	}
	kid.Store(false)
	if got := ownChannels(t, s, 7); len(got) != 2 {
		t.Errorf("no longer a Kids account, they see %v", got)
	}
}

func TestSavingAViewerSourceIsLimited(t *testing.T) {
	clock := &testClock{now: guideTestNow}
	s, p := viewerSourceService(t, Options{Now: clock.Now})
	in := ViewerSourceInput{Name: "Mine", PlaylistURL: viewerProviderURL + "/0.m3u", Username: "me", Password: "one"}
	save := func() error {
		_, err := s.SaveViewerSource(t.Context(), 7, in)
		return err
	}
	if err := save(); err != nil {
		t.Fatal(err)
	}
	reads := p.reads.Load()
	in.Name, in.Password = "Renamed", "" // the saved password
	if err := save(); !errors.Is(err, errViewerSourceRecent) {
		t.Fatalf("the same source was read again at once: %v", err)
	}
	if p.reads.Load() != reads {
		t.Fatal("a refused save read the provider")
	}
	in.Password = "two" // a new sign-in may be tried at once
	if err := save(); err != nil {
		t.Fatal(err)
	}
	for i := 2; i < maxViewerSourceTries; i++ {
		in.PlaylistURL = fmt.Sprintf("%s/%d.m3u", viewerProviderURL, i)
		if err := save(); err != nil {
			t.Fatalf("try %d: %v", i+1, err)
		}
	}
	reads = p.reads.Load()
	in.PlaylistURL = viewerProviderURL + "/more.m3u"
	var refused ViewerSourceError
	if err := save(); !errors.As(err, &refused) || errors.Is(err, errViewerSourceRecent) {
		t.Fatalf("one address too many: %v", err)
	}
	if p.reads.Load() != reads {
		t.Fatal("a refused address was read")
	}
	// Another viewer has their own count.
	addViewerSource(t, s, 8)
	clock.Set(guideTestNow.Add(viewerTryWindow))
	if err := save(); err != nil {
		t.Fatalf("an hour later: %v", err)
	}
	clock.Set(guideTestNow.Add(viewerTryWindow + viewerRefreshGap))
	if err := save(); err != nil {
		t.Fatalf("the same source ten minutes later: %v", err)
	}
}

func TestAViewerSourceIsReadForTwoMinutesAtMost(t *testing.T) {
	s, p := viewerSourceService(t, Options{})
	src := addViewerSource(t, s, 7)
	check := func(what string) {
		t.Helper()
		left := time.Duration(p.budget.Swap(0))
		if left <= 0 || left > viewerRefreshBudget {
			t.Errorf("%s had %v, want at most %v", what, left, viewerRefreshBudget)
		}
	}
	check("a save")
	if _, err := s.RefreshSource(t.Context(), src.ID); err != nil {
		t.Fatal(err)
	}
	check("a refresh")
	var shown ViewerSourceError
	if err := viewerImportError(t.Context(), fmt.Errorf("read: %w", context.DeadlineExceeded)); !errors.As(err, &shown) || !strings.Contains(string(shown), "too long") {
		t.Errorf("out of time: %v", err)
	}
}

func TestViewerChannelsNumberAmongTheirOwn(t *testing.T) {
	s, _ := viewerSourceService(t, Options{})
	ctx := t.Context()
	src := addViewerSource(t, s, 7) // News 1 and News 2, both held
	number := func(viewer int64, source string, lineupUnique bool) []string {
		t.Helper()
		all, err := s.Channels(ctx)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := s.o.DB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		cs := []Channel{{ID: source + "-a", Group: "News"}, {ID: source + "-b", Group: "News"}}
		if err := assignImportedNumbers(ctx, tx, source, viewer, cs, nil, all, s.o.Now(), lineupUnique); err != nil {
			t.Fatal(err)
		}
		return []string{cs[0].Number, cs[1].Number}
	}
	want := []string{"1", "2"}
	for _, unique := range []bool{false, true} {
		if got := number(0, "owner", unique); !slices.Equal(got, want) {
			t.Errorf("unique=%t: a viewer's channels moved the owner's to %v", unique, got)
		}
		if got := number(8, "another", unique); !slices.Equal(got, want) {
			t.Errorf("unique=%t: a viewer's channels moved another viewer's to %v", unique, got)
		}
	}
	owners, err := viewerSourceOwners(ctx, s.o.DB)
	if err != nil || len(owners) != 1 || owners[src.ID] != 7 {
		t.Fatalf("owners = %v, %v", owners, err)
	}
	public := testChannel()
	public.ID, public.Number, public.Group = "public", "1", "News"
	if _, err := s.SaveChannel(ctx, public); err != nil {
		t.Fatal(err)
	}
	if got := number(8, "another", false); !slices.Equal(got, want) {
		t.Errorf("the owner's channel moved a viewer's to %v", got)
	}
}

func TestAViewersOwnChannelIsNotRecorded(t *testing.T) {
	owner, viewer := &core.User{ID: 1, IsOwner: true}, &core.User{ID: 7}
	s := testDVRViewerService(t, Options{
		InputUser:     func(context.Context) (*core.User, error) { return owner, nil },
		Users:         dvrTestUsers{*owner, *viewer},
		ViewerSources: func() bool { return true },
	})
	ctx := t.Context()
	saveAccessChannels(t, s, "public")
	own := testChannel()
	own.ID, own.Number, own.Name, own.Viewer = "own", "9", "Viewer channel", viewer.ID
	if _, err := s.SaveChannel(ctx, own); err != nil {
		t.Fatal(err)
	}
	if err := s.SavePolicy(ctx, Policy{UserID: viewer.ID, Record: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.refreshVirtualGuide(ctx); err != nil {
		t.Fatal(err)
	}
	if got := visibleChannels(t, s, viewer); !slices.Contains(got, "own") {
		t.Fatalf("the viewer sees %v", got)
	}
	if _, err := s.dvrScheduleOnce(ctx, viewer, dvrJobRequest{ChannelID: "own", Minutes: 30}); !errors.Is(err, ErrDVRInvalid) {
		t.Errorf("record now: %v", err)
	}
	now := s.o.Now()
	ps, err := s.GuideForChannels(ctx, viewer, now, now.Add(time.Minute), []string{"own"})
	if err != nil || len(ps) == 0 {
		t.Fatalf("own guide: %d, %v", len(ps), err)
	}
	if _, err := s.DVRRecordProgramme(ctx, viewer, ps[0].ID); !errors.Is(err, ErrDVRInvalid) {
		t.Errorf("record a programme: %v", err)
	}
	channel := "own"
	if err := s.applyRecordingOptions(ctx, viewer, &dvr.Rule{}, frontend.LiveRecordingOptions{ChannelID: &channel}); !errors.Is(err, ErrDVRInvalid) {
		t.Errorf("a series on that channel: %v", err)
	}
	// A series rule picks from the channels the viewer sees; not from this one.
	planned, err := dvrGuide{s}.DVRGuide(ctx, viewer.ID, now, now.Add(time.Minute))
	if err != nil || len(planned) == 0 {
		t.Fatalf("planner guide: %d, %v", len(planned), err)
	}
	for _, p := range planned {
		if p.ChannelID == "own" {
			t.Fatalf("the planner may record %+v", p)
		}
	}
}
