package app

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/playback"
)

type sourceChoiceMedia struct {
	ticketTestResolver
	stubKindEngine
}

func (sourceChoiceMedia) Resolve(_ context.Context, q core.ResolveRequest) (*core.Resolution, error) {
	if len(q.Exclude) > 0 {
		return nil, core.ErrNotAvailable
	}
	return &core.Resolution{Title: q.Title.Key, Release: core.Release{ID: "movie", Name: "Movie.1080p.HEVC", Protocol: core.ProtocolUsenet, Size: 100000}, NZB: []byte("test")}, nil
}
func (sourceChoiceMedia) Open(context.Context, string, []byte) (core.MediaSource, error) {
	return &fakeUsenetKindSource{releaseID: "movie", data: make([]byte, 100000)}, nil
}

type sourceMembership struct {
	*liveMembers
	fail  atomic.Bool
	reads atomic.Int32
}

func (m *sourceMembership) Nodes(ctx context.Context) ([]cluster.Node, error) {
	m.reads.Add(1)
	if m.fail.Load() {
		return nil, errors.New("membership temporarily unavailable")
	}
	return m.liveMembers.Nodes(ctx)
}

func TestSpecialistSourceConversion(t *testing.T) {
	worker := cluster.Node{ID: "worker", Live: true, ProtocolVersion: 1, InternalAddress: "https://worker.invalid", Caps: cluster.Caps{Roles: config.NodeRoles{config.RoleTranscode}, Transcode: true}}
	self := cluster.NewSolo(cluster.Local{Identity: cluster.Identity{NodeID: "source"}, Roles: config.NodeRoles{config.RoleSource}}, nil)
	members := &sourceMembership{liveMembers: &liveMembers{fakeMembers: fakeMembers{Solo: self}}}
	a := &App{cluster: members, log: quietLog()}
	tc := sourceProbeOnly{app: a}
	for _, kind := range []string{"live", "read failure", "missing", "mixed", "disabled", "draining", "server", "off", "solo"} {
		t.Run(kind, func(t *testing.T) {
			n := worker
			cfg := config.Config{}
			var tr core.Transcoder = tc
			switch kind {
			case "missing":
				n.Live = false
			case "disabled":
				n.Caps.VideoTranscoding = "off"
			case "draining":
				n.Draining = true
			case "server":
				n.Caps.Roles = nil
			case "off":
				cfg.Transcode.VideoTranscoding = "off"
			case "solo":
				tr = directOnly{}
			}
			members.set(n)
			if kind == "mixed" {
				n.ID, n.Draining = "leaving", true
				members.set(n, worker)
			}
			members.reads.Store(0)
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go a.runBudgets(ctx)
				synctest.Wait()
				if kind == "read failure" {
					if tc.VideoTranscodingOff() {
						t.Fatal("live worker unavailable before error")
					}
					members.fail.Store(true)
					time.Sleep(budgetPoll)
					synctest.Wait()
					members.fail.Store(false)
				}
				cancel()
				synctest.Wait()
			})
			for _, protocol := range []string{"jellyfin", "plex", "vela"} {
				t.Run(protocol, func(t *testing.T) {
					title := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Movie", Runtime: time.Minute}
					m, err := playback.New(playback.Deps{
						Resolver: sourceChoiceMedia{}, Engine: sourceChoiceMedia{},
						Catalog:    policyTestCatalog{titles: []core.Title{title}},
						Transcoder: tr, Logger: quietLog(),
						SelectProfile: func(core.ClientCaps, *core.User, string) core.QualityProfile { return core.QualityProfile{} },
						NativeProbe: func(context.Context, core.MediaSource) (*core.MediaInfo, error) {
							return &core.MediaInfo{Container: "mkv", Duration: time.Minute, Size: 100000, Streams: []core.StreamInfo{
								{Type: "video", Codec: "hevc", Width: 1920, Height: 1080},
								{Type: "audio", Codec: "aac", Index: 1, Channels: 2},
							}}, nil
						},
					}, cfg, playback.Options{DataDir: t.TempDir()})
					if err != nil {
						t.Fatal(err)
					}
					defer m.Close()
					caps := core.ClientCaps{Protocol: core.Protocol(protocol), VideoCodecs: []string{"h264"}, Containers: []string{"mp4"}, AudioCodecs: []string{"aac"}}
					ps, _, err := m.PrepareSurfaceSource(t.Context(), &core.User{ID: 1}, title.Key, caps, "", false)
					if kind != "live" && kind != "mixed" && kind != "read failure" {
						if !errors.Is(err, core.ErrVideoTranscodingDisabled) {
							t.Fatalf("expected conversion refusal, got %v", err)
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					d := tr.Decide(ps.Info, caps, core.DecideOptions{DirectPlay: true, DirectStream: true, SubtitleStream: -1, AudioStream: -1})
					if d.Kind != core.DecisionTranscode || d.VideoCopy {
						t.Fatalf("decision %+v", d)
					}
				})
			}
			wantReads := int32(1)
			if kind == "read failure" {
				wantReads++
			}
			if got := members.reads.Load(); got != wantReads {
				t.Fatalf("membership reads including all source choices = %d, want %d budget passes", got, wantReads)
			}
		})
	}
}
