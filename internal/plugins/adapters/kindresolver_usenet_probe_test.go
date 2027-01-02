package adapters

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/kindstream"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/segcache"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/stream"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

type probeTestCatalog struct{ core.Catalog }
type probeTestTranscoder struct{ core.Transcoder }

type unreadableProbeSource struct{ kindstream.ByteSource }

func (unreadableProbeSource) ReadAt([]byte, int64) (int, error) {
	return 0, errors.New("duration verification must use the persisted probe")
}

func TestUsenetCheckProbeWarmsOpenDurationVerification(t *testing.T) {
	if os.Getenv("ETHER_TEST_USENET_PROBE") != "1" {
		t.Skip("set ETHER_TEST_USENET_PROBE=1 to run the NNTP and durable playback probe test")
	}
	ctx := t.Context()
	original, err := os.ReadFile("../../transcode/testdata/nativeprobe/hevc_hdr10_eac3_ac3_moovtail.mp4")
	if err != nil {
		t.Fatal(err)
	}
	// Keep the sample offsets intact and move moov beyond the initial
	// header read so it has to be fetched from different NNTP articles.
	moov := bytes.Index(original, []byte("moov")) - 4
	mdat := bytes.Index(original, []byte("mdat")) - 4
	if mdat < 0 || moov <= mdat {
		t.Fatal("expected mdat before moov in fixture")
	}
	padding := make([]byte, 1<<20)
	data := bytes.Join([][]byte{original[:moov], padding, original[moov:]}, nil)
	binary.BigEndian.PutUint32(data[mdat:], uint32(moov-mdat+len(padding)))
	server := nntptest.Start(t, nntptest.Options{})
	post, err := server.Post(map[string][]byte{"movie.mp4": data}, 64<<10, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	fetcher := usenet.New([]config.UsenetProvider{server.Provider("test", 4)}, usenet.Options{})
	t.Cleanup(func() { _ = fetcher.Close() })
	streamEngine := stream.New(fetcher, nil, stream.Options{}, nil)
	t.Cleanup(func() { _ = streamEngine.Close() })
	engine := debrid.NewEngine(nil, debrid.EngineOptions{Inner: (&StreamSources{}).WrapEngine(streamEngine)})
	t.Cleanup(func() { _ = engine.Close() })
	const ref = "test-nzb-ref"
	indexer := &stubUsenetIndexer{fetchFn: func(context.Context, core.Release) ([]byte, error) {
		return post.NZB, nil
	}}

	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := config.Defaults(t.TempDir())
	newPlayback := func() *playback.Manager {
		pb, err := playback.New(playback.Deps{
			DB: db, Engine: engine, Resolver: resolver.New(nil, nil, nil, cfg, resolver.Options{}),
			Catalog: &probeTestCatalog{}, Transcoder: &probeTestTranscoder{},
			SelectProfile: func(core.ClientCaps, *core.User, string) core.QualityProfile { return core.QualityProfile{} },
		}, cfg, playback.Options{DataDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pb.Close() })
		return pb
	}
	kr := NewKindResolver(KindResolverDeps{Indexer: indexer, Engine: engine, ProbeCache: newPlayback()})
	t.Cleanup(kr.Close)
	const pluginID = "p.probe"
	query := core.SourceQuery{Kind: "usenet_check", NZBRef: ref, Probe: true}
	limited := core.WithBackgroundBudget(ctx, func(ctx context.Context, resource, _ string, n int64) error {
		if core.MeteredUsenetBody(ctx) && resource == "bytes" && n > 0 {
			return core.ErrBudgetExhausted
		}
		return nil
	})
	candidates, err := kr.ResolveSources(limited, pluginID, query)
	if err != nil || len(candidates) != 1 || candidates[0].UsenetCheck == nil {
		t.Fatalf("budgeted usenet_check: %+v, %v", candidates, err)
	}
	if verdict := candidates[0].UsenetCheck; !verdict.Available || verdict.Probe != nil || verdict.ProbeError != "budget_exhausted" {
		t.Fatalf("expected available verdict with exhausted probe budget, got %+v", verdict)
	}

	candidates, err = kr.ResolveSources(ctx, pluginID, query)
	if err != nil || len(candidates) != 1 || candidates[0].UsenetCheck == nil {
		t.Fatalf("usenet_check: %+v, %v", candidates, err)
	}
	verdict := candidates[0].UsenetCheck
	if !verdict.Available || verdict.Probe == nil || verdict.Probe.DurationSec <= 0 || verdict.Probe.Width == 0 || verdict.Probe.SizeBytes != int64(len(data)) {
		t.Fatalf("expected passing verdict and measured container facts, got %+v", verdict)
	}

	// A fresh manager reads release_probes from the database. A deliberately
	// wrong declared duration proves open-time verification used those facts.
	play := NewKindResolver(KindResolverDeps{Indexer: indexer, Engine: engine, ProbeCache: newPlayback()})
	t.Cleanup(play.Close)
	var articleFetched atomic.Bool
	server.SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "BODY" || cmd == "STAT" {
			articleFetched.Store(true)
			return nntptest.Fault{Code: 430, Text: "article reads disabled after check"}
		}
		return nntptest.Fault{}
	})
	src := core.PlayableSource{
		Pattern: "release", Release: &core.ReleaseHint{NZBURL: core.PluginNZBRefPrefix + ref},
		DurationSec: verdict.Probe.DurationSec + 60, DurationToleranceSec: 1,
	}
	_, err = kindstream.Open(ctx, src, kindstream.Deps{
		OpenRelease: play.openRelease,
		ProbeMedia: func(ctx context.Context, src core.PlayableSource, bs kindstream.ByteSource) (*core.MediaInfo, error) {
			return play.probeOpenByteSource(ctx, pluginID, src, "", unreadableProbeSource{bs})
		},
	})
	if !errors.Is(err, kindstream.ErrDurationMismatch) {
		t.Fatalf("expected cached duration to reject mismatched source, got %v", err)
	}
	if articleFetched.Load() {
		t.Fatal("open fetched an article after usenet_check")
	}
}

type stalledHeldUsenetCache struct {
	*segcache.Cache
	entered, resume chan struct{}
}

func (c *stalledHeldUsenetCache) ReadIndexedSegment(id string, part int) ([]byte, bool) {
	close(c.entered)
	<-c.resume
	return c.Cache.ReadIndexedSegment(id, part)
}

func TestStopEndsWrappedUsenetFetchingWhileHeldReadIsStalled(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	const part = 64 << 10
	data := make([]byte, 64*part)
	copy(data, []byte{0x1a, 0x45, 0xdf, 0xa3})
	server := nntptest.Start(t, nntptest.Options{})
	doc, err := server.PostFiles(map[string][]byte{"fixture.mkv": data}, part)
	if err != nil {
		t.Fatal(err)
	}
	cache, err := segcache.Open(t.TempDir(), 1<<30, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	disk := &stalledHeldUsenetCache{Cache: cache, entered: make(chan struct{}), resume: make(chan struct{})}
	fetcher := usenet.New([]config.UsenetProvider{server.Provider("test", 4)}, usenet.Options{})
	t.Cleanup(func() { _ = fetcher.Close() })
	engine := stream.New(fetcher, disk, stream.Options{ReadAheadMin: 1, ReadAheadMax: 1}, nil)
	t.Cleanup(func() { _ = engine.Close() })

	cfg := config.Defaults(t.TempDir())
	m, err := playback.New(playback.Deps{
		Engine: engine, Resolver: resolver.New(nil, nil, nil, cfg, resolver.Options{}),
		Catalog: &probeTestCatalog{}, Transcoder: &probeTestTranscoder{},
		HLSLookup:     func(string) (core.HLSSession, bool) { return nil, false },
		SelectProfile: func(core.ClientCaps, *core.User, string) core.QualityProfile { return core.QualityProfile{} },
		NativeProbe: func(_ context.Context, src core.MediaSource) (*core.MediaInfo, error) {
			return &core.MediaInfo{Container: "mkv", Duration: time.Minute, Size: src.Size(), Streams: []core.StreamInfo{
				{Type: "video", Codec: "h264", Width: 320, Height: 180},
			}}, nil
		},
	}, cfg, playback.Options{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	indexer := &stubUsenetIndexer{fetchFn: func(context.Context, core.Release) ([]byte, error) { return doc, nil }}
	r := NewKindResolver(KindResolverDeps{Engine: engine, Indexer: indexer})
	t.Cleanup(r.Close)
	ps, err := m.PrepareKind(ctx, &core.User{ID: 1}, core.KindInput{
		Title: &core.Title{Key: core.PluginKey(1), Type: core.TypeMovie, Title: "Fixture"},
		Open: func(ctx context.Context) (core.MediaSource, error) {
			return r.openRelease(ctx, core.ReleaseHint{NZBURL: "https://idx.example/fixture.nzb"})
		},
	}, core.ClientCaps{ClientID: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	src, _, release, ok := m.SourceReader(ps.ID)
	if !ok {
		t.Fatal("no session source")
	}
	defer release()
	const heldOff = 16 * part
	prefetch := src.(core.PrefetchReaderAt)
	before := server.Stats().Commands["BODY"]
	if n, err := prefetch.ReadAtPrefetchContext(ctx, make([]byte, 1), heldOff); n != 1 || err != nil {
		t.Fatalf("cache fill: %d bytes, %v", n, err)
	}
	if server.Stats().Commands["BODY"] <= before {
		t.Fatal("the cache fill did not reach the test provider")
	}
	held := src.(core.HeldReaderAt)
	for held.HeldFrom(heldOff, 1) == 0 {
		select {
		case <-ctx.Done():
			t.Fatal("cached part did not reach the disk index")
		case <-time.After(time.Millisecond):
		}
	}
	heldDone := make(chan struct{})
	go func() {
		defer close(heldDone)
		_, _ = held.ReadHeldAtContext(ctx, make([]byte, 1), heldOff)
	}()
	defer func() {
		close(disk.resume)
		<-heldDone
	}()
	select {
	case <-disk.entered:
	case <-ctx.Done():
		t.Fatal("held read did not reach the gated disk")
	}

	// Stop before the pending provider work uses the still-referenced source.
	before = server.Stats().Commands["BODY"]
	stopped := make(chan struct{})
	go func() {
		m.Stop(ps.ID)
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("playback stop waited for the stalled cache read")
	}
	if n, err := prefetch.ReadAtPrefetchContext(ctx, make([]byte, 1), 56*part); n != 0 || err == nil {
		t.Errorf("provider read after stop = %d bytes, %v", n, err)
	}
	if got := server.Stats().Commands["BODY"] - before; got != 0 {
		t.Errorf("%d provider requests after the viewer stopped", got)
	}
}
