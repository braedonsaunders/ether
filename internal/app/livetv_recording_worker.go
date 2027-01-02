package app

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/kindstream"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/nodewire/outbound"
)

func (a *App) openPlacedRecording(ctx context.Context, source core.PlayableSource) (kindstream.ByteSource, error) {
	id, checkClock := strings.CutSuffix(source.URL, recordingClockProbe)
	if id == "" || strings.ContainsAny(id, "/\\?") {
		return nil, core.ErrSourceUnavailable
	}
	endpoint, tr, err := a.recordingTransport(ctx, id)
	if err != nil {
		return nil, err
	}
	endpoint.Path = liveTVWorkerPath + "recording/" + id
	client := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return openPlacedRecordingBytes(ctx, source, endpoint, client, checkClock)
}

func (a *App) recordingTransport(ctx context.Context, id string) (*url.URL, *outbound.Transport, error) {
	if a.liveTVRemote() {
		endpoint, tr, err := a.liveTVTransport(ctx, true)
		if err != nil {
			if node := a.offlineLiveTVNodeName(ctx); node != "" {
				return nil, nil, &core.RecordingNodeOfflineError{Node: node}
			}
		}
		return endpoint, tr, err
	}
	if !a.recordingPeersEnabled() || a.liveDVRLibrary == nil {
		return nil, nil, core.ErrSourceUnavailable
	}
	rec, err := a.liveDVRLibrary.store.Recording(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	peer, err := a.recordingPeer(ctx, rec, false)
	if err != nil {
		return nil, nil, err
	}
	endpoint, tr, err := a.privateTransport(ctx, a.deployment.getGuard(), peer, false)
	if err != nil {
		return nil, nil, &core.RecordingNodeOfflineError{Node: peer.ID}
	}
	tr.ResponseHeaderTimeout(3 * time.Second)
	return endpoint, tr, nil
}

func openPlacedRecordingBytes(ctx context.Context, source core.PlayableSource, endpoint *url.URL, client *http.Client, checkClock bool) (kindstream.ByteSource, error) {
	var clock string
	if checkClock {
		// Pin the first playback's choice for all its later byte ranges.
		// If the probe needs longer, this playback uses the original file.
		read, cancel := context.WithTimeout(ctx, time.Second)
		probe := *endpoint
		probe.RawQuery = "clock=auto"
		if req, err := http.NewRequestWithContext(read, http.MethodHead, probe.String(), nil); err == nil {
			if resp, err := client.Do(req); err == nil {
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					clock = resp.Header.Get(recordingClockHeader)
				}
			}
		}
		cancel()
		if clock != "" {
			pinned := *endpoint
			pinned.RawQuery = "clock=" + url.QueryEscape(clock)
			endpoint = &pinned
		}
	}
	rangeSource := source
	rangeSource.Pattern, rangeSource.URL = kindstream.PatternRange, endpoint.String()
	file, err := kindstream.Open(ctx, rangeSource, kindstream.Deps{
		HTTP: client,
		AllowHost: func(host, _ string) error {
			if host != endpoint.Hostname() {
				return core.ErrUnauthorized
			}
			return nil
		},
	})
	if err == nil && clock != "" {
		file = &dvrClockByteSource{ByteSource: file, repaired: file, resumeLimit: time.Duration(source.DurationSec * float64(time.Second))}
	}
	return file, err
}

func (a *App) servePlacedRecording(w http.ResponseWriter, r *http.Request, id string) {
	if id == "" || strings.ContainsAny(id, "/\\") || a.liveDVRLibrary == nil {
		http.NotFound(w, r)
		return
	}
	rec, err := a.liveDVRLibrary.store.Recording(r.Context(), id)
	if err != nil || a.recordingPeersEnabled() && !a.livetv.MatchesRecordingFile(rec) {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodHead && r.URL.Query().Get("presence") == "1" {
		w.WriteHeader(http.StatusOK)
		return
	}
	if rec.Status != dvr.JobCompleted && rec.Status != dvr.JobPartial {
		http.NotFound(w, r)
		return
	}
	file, info, err := openDVRPlaybackFile(a.liveTVDVRSettings().Dir, rec.Path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer file.Close()
	var media io.ReadSeeker = file
	if rec.Gaps > 0 {
		clock := r.URL.Query().Get("clock")
		if clock == "auto" && r.Method == http.MethodHead {
			read, cancel := context.WithTimeout(r.Context(), time.Second)
			if plan := a.liveDVRLibrary.playbackClock(read, rec, info); plan != nil && len(plan.Spans) != 0 {
				w.Header().Set(recordingClockHeader, recordingClockVersion(info))
			}
			cancel()
		} else if clock == recordingClockVersion(info) {
			if plan := knownRecordingClock(rec, info); plan != nil && len(plan.Spans) != 0 {
				media = io.NewSectionReader(livetv.DVRClockReader(file, info.Size(), plan.Spans), 0, info.Size())
			}
		}
	}
	w.Header().Set("Content-Type", "video/mp2t")
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, info.Name(), info.ModTime(), media)
}

func openDVRPlaybackFile(rootPath, path string) (*os.File, os.FileInfo, error) {
	rel, err := filepath.Rel(rootPath, path)
	if err != nil || !filepath.IsLocal(rel) || rel == "." {
		return nil, nil, core.ErrSourceUnavailable
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()
	file, err := root.Open(rel)
	if err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		file.Close()
		return nil, nil, core.ErrSourceUnavailable
	}
	return file, info, nil
}

// offlineLiveTVNodeName names the dedicated Live TV node when it is not a live
// placement candidate, for messages about recordings kept on its disk. It
// returns "" when no dedicated node is set or it is available.
func (a *App) offlineLiveTVNodeName(ctx context.Context) string {
	if !a.clustered() {
		return ""
	}
	id := a.cfg.Get().LiveTV.NodeID
	if id == "" {
		return ""
	}
	read, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	nodes, err := a.cluster.AllNodes(read)
	if err != nil || liveTVDedicatedAvailable(nodes, id) {
		return ""
	}
	for _, n := range nodes {
		if n.ID == id && strings.TrimSpace(n.Name) != "" {
			return strings.TrimSpace(n.Name)
		}
	}
	return id
}
