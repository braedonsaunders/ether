package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/kindstream"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/pluginitems"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
)

type recordingBus struct {
	cluster.Cluster
	bus clusterbus.Bus
}

func (b recordingBus) Publish(ctx context.Context, topic string, data []byte) error {
	return b.bus.Publish(ctx, topic, data)
}
func (b recordingBus) Subscribe(topic string, fn func([]byte)) func() {
	return b.bus.Subscribe(topic, fn)
}

func startRecordingLibrary(t *testing.T, a *App, hub *clusterbus.Hub) {
	t.Helper()
	ctx := t.Context()
	m := a.cluster.(*stubMembership)
	m.Cluster = recordingBus{m.Cluster, hub.Node(a.clusterNodeID())}
	libs, err := libraries.New(ctx, a.db, libraries.Options{})
	if err != nil {
		t.Fatal(err)
	}
	items, err := pluginitems.New(ctx, a.db, pluginitems.Options{DisableWriteChunkBudget: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(items.Close)
	a.libraries = libs
	a.pluginsRT = &pluginRuntime{pluginitems: items, kindCatalog: adapters.AttachKindCatalog(ctx, adapters.KindCatalogDeps{Items: items, Libraries: libs})}
	a.buildDVRLibrary(ctx)
	t.Cleanup(func() {
		a.background.Close()
		for _, close := range a.closers {
			close()
		}
	})
	waitIdle(&a.background)
}

func savePeerRecording(t *testing.T, a *App) (dvr.Recording, []byte) {
	t.Helper()
	dir := filepath.Join(a.liveTVDVRSettings().Dir, "Show")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	raw := bytes.Repeat([]byte("example recording"), 1024)
	rec := dvr.Recording{JobID: "show", UserID: 1, Path: filepath.Join(dir, "episode.ts"), Status: dvr.JobCompleted, SizeBytes: int64(len(raw)), DurationMS: 65000, Programme: dvr.Programme{Title: "Show", EpisodeTitle: "Episode", Season: 1, Episode: 1, Start: time.Now()}}
	if err := os.WriteFile(rec.Path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.liveDVRLibrary.store.SaveRecording(t.Context(), &rec); err != nil {
		t.Fatal(err)
	}
	return rec, raw
}

func deletePeerRecording(t *testing.T, a *App, id string) int {
	t.Helper()
	w := httptest.NewRecorder()
	a.livetv.Handler().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/dvr/recordings/"+id, nil))
	return w.Code
}

func TestFirstRecordingOnPeer(t *testing.T) {
	ctx := t.Context()
	entry, worker := recordingPeers(t, nil)
	hub := clusterbus.NewHub()
	startRecordingLibrary(t, entry, hub)
	startRecordingLibrary(t, worker, hub)
	waitChange := func(before uint64) {
		t.Helper()
		guard := time.After(10 * time.Second)
		for entry.libraries.Generation() == before {
			select {
			case <-guard:
				t.Fatal("peer never invalidated its recording library")
			default:
				runtime.Gosched()
			}
		}
	}
	before := entry.libraries.Generation()
	rec, raw := savePeerRecording(t, worker)
	if _, err := worker.liveDVRLibrary.sync(ctx); err != nil {
		t.Fatal(err)
	}
	waitChange(before)
	lib, err := entry.libraries.ByPluginKind(ctx, dvrLibraryPlugin, dvrTVKind)
	if err != nil || !entry.pluginsRT.kindCatalog.IsPluginLibraryActive(ctx, lib) {
		t.Fatal("peer did not register Recorded TV", err)
	}
	l := entry.liveDVRLibrary
	show, _ := dvrShowID(rec.Programme)
	if _, _, err := l.items.GetByExternal(ctx, dvrLibraryPlugin, dvrTVKind, show); err != nil {
		t.Fatal(err)
	}
	seasons, err := l.children(ctx, show)
	if err != nil || len(seasons) != 1 {
		t.Fatal(seasons, err)
	}
	episodes, err := l.children(ctx, seasons[0].Ref.External())
	if err != nil || len(episodes) != 1 {
		t.Fatal(episodes, err)
	}
	src, err := l.resolve(ctx, episodes[0])
	if err != nil || len(src) != 1 || src[0].Path != "" {
		t.Fatal(src, err)
	}
	file, err := entry.openPlacedRecording(ctx, src[0])
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	buf := make([]byte, 87)
	if _, err := file.ReadAt(buf, 7123); err != nil || !bytes.Equal(buf, raw[7123:7210]) {
		t.Fatal("seek", err)
	}
	before = entry.libraries.Generation()
	if code := deletePeerRecording(t, worker, rec.ID); code != 200 {
		t.Fatal(code)
	}
	waitIdle(&worker.background)
	waitChange(before)
	if _, _, err := l.items.GetByExternal(ctx, dvrLibraryPlugin, dvrTVKind, show); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("show remained", err)
	}
}

func TestPeerRecordingFiles(t *testing.T) {
	ctx := t.Context()
	entry, worker := recordingPeers(t, nil)
	rec, _ := savePeerRecording(t, worker)
	src := core.PlayableSource{URL: rec.ID, Pattern: "file", Size: rec.SizeBytes, MIME: "video/mp2t"}
	if f, err := entry.openPlacedRecording(ctx, src); err != nil {
		t.Error(err)
	} else {
		f.Close()
	}
	nodes := entry.cluster.(*stubMembership).nodes()
	nodes[1].Live = false
	var offline *core.RecordingNodeOfflineError
	if _, err := entry.openPlacedRecording(ctx, src); !errors.As(err, &offline) {
		t.Error("missing offline reason", err)
	}
	_, _, err := kindstream.OpenSources(ctx, []core.PlayableSource{src}, kindstream.Deps{OpenFile: entry.openPlacedRecording})
	if code, _, text := frontend.PlaybackSourceProblem(err); code != "recording_unavailable" {
		t.Error("playback lost the offline reason", text, err)
	}
	// A server that was stopped leaves the cluster, and its name with it.
	rec.Writer = nodes[1].ID
	if err := worker.liveDVRLibrary.store.SaveRecording(ctx, &rec); err != nil {
		t.Fatal(err)
	}
	members := entry.cluster.(*stubMembership)
	all := members.nodes
	members.nodes = func() []cluster.Node { return all()[:1] }
	_, err = entry.openPlacedRecording(ctx, src)
	if _, _, text := frontend.PlaybackSourceProblem(err); text != core.RecordingNodeUnknownMessage {
		t.Errorf("a server that left is named %q: %v", text, err)
	}
	members.nodes = all
	nodes[1].Live = true
	if code := deletePeerRecording(t, entry, rec.ID); code != 200 {
		t.Fatal("delete", code)
	}
	if _, err := os.Stat(filepath.Dir(rec.Path)); !os.IsNotExist(err) {
		t.Fatal("recording directory left", err)
	}
}

// A lost transaction after unlink leaves a row, so the next owner request
// must consult the writer even if no peer reports the file any more.
func TestPeerRecordingRemovalRetry(t *testing.T) {
	ctx := t.Context()
	entry, worker := recordingPeers(t, nil)
	rec, _ := savePeerRecording(t, worker)
	rec.Writer = worker.clusterNodeID()
	st := worker.liveDVRLibrary.store
	if err := st.SaveRecording(ctx, &rec); err != nil {
		t.Fatal(err)
	}
	lost := errors.New("rollback after unlink")
	if err := st.RemoveHeldRecording(ctx, rec, true, nil, func() error {
		if err := os.Remove(rec.Path); err != nil {
			return err
		}
		return lost
	}); !errors.Is(err, lost) {
		t.Fatal(err)
	}
	if _, err := st.Recording(ctx, rec.ID); err != nil {
		t.Fatal(err)
	}
	if code := deletePeerRecording(t, entry, rec.ID); code != 200 {
		t.Fatal(code)
	}
	if _, err := st.Recording(ctx, rec.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatal(err)
	}
}

func TestPeerRecordingRelocation(t *testing.T) {
	ctx := t.Context()
	entry, worker := recordingPeers(t, nil)
	for _, present := range []bool{true, false} {
		rec, raw := savePeerRecording(t, worker)
		rec.MediaPrefix = &dvr.MediaPrefix{Size: 4096, Hash: fmt.Sprintf("%x", sha256.Sum256(raw[:4096]))}
		rec.Writer = "former"
		if err := worker.liveDVRLibrary.store.SaveRecording(ctx, &rec); err != nil {
			t.Fatal(err)
		}
		if present {
			f, err := entry.openPlacedRecording(ctx, core.PlayableSource{URL: rec.ID, Pattern: "file", Size: rec.SizeBytes, MIME: "video/mp2t"})
			if err != nil {
				t.Fatal(err)
			}
			f.Close()
		} else if err := os.Remove(rec.Path); err != nil {
			t.Fatal(err)
		}
		if code := deletePeerRecording(t, entry, rec.ID); code != 200 {
			t.Fatal(code)
		}
		if _, err := os.Stat(rec.Path); !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
}

func TestPeerRecordingRetention(t *testing.T) {
	ctx := t.Context()
	entry, worker := recordingPeers(t, nil)
	st := worker.liveDVRLibrary.store
	rule := dvr.Rule{UserID: 1, Title: "Show", SlotMinute: -1, Enabled: true, Keep: dvr.Keep{Mode: dvr.KeepDays, N: 2}}
	if err := st.SaveRule(ctx, &rule); err != nil {
		t.Fatal(err)
	}
	dir := worker.liveTVDVRSettings().Dir
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	rec := dvr.Recording{Writer: worker.clusterNodeID(), JobID: "show", RuleID: rule.ID, UserID: 1, Path: filepath.Join(dir, "old.ts"), Status: dvr.JobPartial, SizeBytes: 4, Created: time.Now().Add(-72 * time.Hour)}
	if err := os.WriteFile(rec.Path, []byte("part"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveRecording(ctx, &rec); err != nil {
		t.Fatal(err)
	}
	policy := &dvr.RetentionPolicy{Keep: rule.Keep, Now: time.Now()}
	if _, err := st.ProtectRecording(ctx, rec.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := entry.removeRemoteRecording(ctx, rec, false, policy); err == nil {
		t.Fatal("deleted a protected recording")
	}
	if _, err := st.ProtectRecording(ctx, rec.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := entry.removeRemoteRecording(ctx, rec, false, policy); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(rec.Path); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestPeerRecordingMissingVolume(t *testing.T) {
	ctx := t.Context()
	entry, worker := recordingPeers(t, nil)
	rec, _ := savePeerRecording(t, worker)
	rec.Writer = worker.clusterNodeID()
	st := worker.liveDVRLibrary.store
	if err := st.SaveRecording(ctx, &rec); err != nil {
		t.Fatal(err)
	}
	root := worker.liveTVDVRSettings().Dir
	if err := os.Rename(root, root+".away"); err != nil {
		t.Fatal(err)
	}
	for _, a := range []*App{entry, worker} {
		w := httptest.NewRecorder()
		a.livetv.Handler().ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodDelete, "/dvr/recordings/"+rec.ID, nil))
		if w.Code == 200 || !bytes.Contains(w.Body.Bytes(), []byte("recording file is unavailable")) {
			t.Error(w.Code, w.Body.String())
		}
		if _, err := st.Recording(ctx, rec.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Rename(root+".away", root); err != nil {
		t.Fatal(err)
	}
	if code := deletePeerRecording(t, entry, rec.ID); code != 200 {
		t.Fatal(code)
	}
}

func TestPeerRecordingKnownWriter(t *testing.T) {
	entry, worker := recordingPeers(t, nil)
	rec, _ := savePeerRecording(t, worker)
	rec.Writer = worker.clusterNodeID()
	m := entry.cluster.(*stubMembership)
	nodes := append(m.nodes(), cardMember(t, "unrelated", false))
	m.nodes = func() []cluster.Node { return nodes }
	var attempts atomic.Int32
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{ConnectStart: func(string, string) { attempts.Add(1) }})
	peer, err := entry.recordingPeer(ctx, rec, false)
	if err != nil || peer.ID != rec.Writer || attempts.Load() != 1 {
		t.Fatal(peer.ID, attempts.Load(), err)
	}
}

func TestPeerRecordingIdentity(t *testing.T) {
	for _, mode := range []string{"clean exit", "other disk", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			entry, worker := recordingPeers(t, nil)
			rec, raw := savePeerRecording(t, worker)
			rec.Writer = worker.clusterNodeID()
			if mode == "legacy" {
				rec.Writer = ""
			}
			rec.MediaPrefix = &dvr.MediaPrefix{Size: 4096, Hash: fmt.Sprintf("%x", sha256.Sum256(raw[:4096]))}
			st := entry.liveDVRLibrary.store
			if err := st.SaveRecording(ctx, &rec); err != nil {
				t.Fatal(err)
			}
			m := entry.cluster.(*stubMembership)
			nodes := m.nodes()
			nodes[1].Live = false
			if mode == "clean exit" {
				m.nodes = func() []cluster.Node { return nodes[:1] }
			} else {
				entry.opts.DataDir = worker.opts.DataDir
				root := entry.liveTVDVRSettings().Dir
				if err := os.Rename(root, root+".away"); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(rec.Path), 0700); err != nil {
					t.Fatal(err)
				}
				wrong := bytes.Repeat([]byte("x"), len(raw))
				if err := os.WriteFile(rec.Path, wrong, 0600); err != nil {
					t.Fatal(err)
				}
				tv, _ := dvrLibraryItems([]dvr.Recording{rec})
				item := tv[len(tv)-1]
				item.Ref = core.NewItemRef(dvrLibraryPlugin, dvrTVKind, item.ID)
				if sources, err := entry.liveDVRLibrary.resolve(ctx, item); err == nil && len(sources) > 0 && sources[0].Path != "" {
					t.Error("selected unrelated file")
				}
			}
			if code := deletePeerRecording(t, entry, rec.ID); code != 200 {
				t.Fatal(code)
			}
			if _, err := st.Recording(ctx, rec.ID); !errors.Is(err, core.ErrNotFound) {
				t.Fatal("delete left row", err)
			}
			if _, err := os.Stat(rec.Path); err != nil {
				t.Error("wrong file removed", err)
			}
			pending, err := st.PendingRecordingRemovals(ctx)
			if err != nil || len(pending) != 1 || pending[0].Writer != rec.Writer || pending[0].MediaPrefix == nil {
				t.Fatal("lost queued identity", pending, err)
			}
		})
	}
}
