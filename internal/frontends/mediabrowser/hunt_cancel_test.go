package mediabrowser

import (
	"context"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type huntSessions = frontendtest.Sessions
type huntPreroll struct{ huntSessions }

func (huntPreroll) PrerollSessionReady(frontend.SessionAccess, frontend.RatingKey, string) bool {
	return false
}
func (huntPreroll) KeepPrerollAlive(frontend.SessionAccess, frontend.RatingKey, string, bool) {}

func TestHuntCancelledLiveOpenReturnsSession(t *testing.T) {
	guid, _ := ids.StringGUID(ids.Channel, "channel-1")
	for _, protocol := range []string{"jellyfin", "emby"} {
		for _, path := range []string{"/LiveStreams/Open?OpenToken=" + guid, "/Items/" + guid + "/PlaybackInfo", "/universal", "/intro", "/reopen"} {
			t.Run(protocol+path, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				held, started, stopCalled := false, false, false
				broker := frontendtest.Sessions{
					PlanFunc: func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error) {
						return frontend.PlayPlan{ID: "p"}, nil
					},
					OpenFunc: func(context.Context, frontend.OpenRequest) (frontend.Session, error) {
						held = true
						return frontend.Session{ID: "s"}, nil
					},
					StartStreamFunc: func(context.Context, frontend.SessionAccess, string, frontend.StreamRequest) (string, error) {
						started = true
						cancel()
						return "", context.Canceled
					},
					StopFunc: func(cleanup context.Context, _ frontend.SessionAccess, id string) error {
						stopCalled = true
						if err := cleanup.Err(); err != nil {
							return err
						}
						if id == "s" {
							held = false
						}
						return nil
					},
				}
				host := frontend.Host{Sessions: broker, Capabilities: frontendtest.Capabilities{},
					Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return &frontend.Viewer{ID: 1}, nil }},
					LiveTV: frontendtest.LiveTV{ResolveChannelFunc: func(context.Context, *frontend.Viewer, string) (frontend.LiveChannel, error) {
						return frontend.LiveChannel{ID: "channel-1"}, nil
					}}}
				mount := (Jellyfin{MachineID: "test"}).Mount
				if protocol == "emby" {
					mount = (Emby{MachineID: "test"}).Mount
				}
				inst, err := mount(t.Context(), host)
				if err != nil {
					t.Fatal(err)
				}
				defer inst.Close(t.Context())
				w := httptest.NewRecorder()
				r := httptest.NewRequestWithContext(ctx, "POST", path, strings.NewReader(`{"IsPlayback":true,"AutoOpenLiveStream":true}`))
				r.Header.Set("X-Emby-Token", "grant")
				access := frontend.SessionAccess{Protocol: frontend.Protocol(protocol), Viewer: &frontend.Viewer{ID: 1}, Device: frontend.Device{ID: "tv"}}
				plan := frontend.PlanRequest{Protocol: access.Protocol, Viewer: access.Viewer, Device: access.Device, Item: 1}
				i := &instance{host: host, protocol: access.Protocol}
				r.Method = "GET"
				switch path {
				case "/universal":
					i.serveUniversalAudio(w, r, access.Viewer, access, 1, "", "", "")
				case "/intro":
					i.host.Sessions = huntPreroll{broker}
					i.resumeIntroStart(r, &introStart{plan: plan, expires: time.Now().Add(time.Hour)}, "master.m3u8", false)
				case "/reopen":
					peer := netip.MustParseAddr("192.0.2.1")
					i.anon = newAnonIndex()
					i.anon.remember(anonEntry{peerAddr: peer, item: 1, viewer: *access.Viewer, device: access.Device, plan: &plan, superseded: true})
					i.reopenAnonymous(r, peer, 1)
				default:
					r.Method = "POST"
					inst.Handler().ServeHTTP(w, r)
				}
				if !started || !stopCalled {
					t.Fatalf("did not exercise failed start cleanup: %d %s", w.Code, w.Body.String())
				}
				if held {
					t.Error("Stop inherited the cancelled tune request and could not release the open session")
				}
			})
		}
	}
}

// A remote Live TV placement needs the context to send the stop to its worker.
type huntArchive struct {
	*frontendtest.CatchUpLive
	sent bool
}

func (h *huntArchive) Stop(ctx context.Context, id string, _ *frontend.User) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h.sent = id == "archive-session"
	return nil
}

func TestHuntCancelledCatchUpStopReachesWorker(t *testing.T) {
	h := &huntArchive{CatchUpLive: frontendtest.NewCatchUpLive()}
	h.Opened.ProgrammeID = h.Item.Programme.ID
	i := &instance{host: frontend.Host{LiveTV: h}, protocol: "jellyfin"}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r := httptest.NewRequestWithContext(ctx, "POST", "/Sessions/Playing/Stopped", nil)
	body := timelineRequest{ItemId: frontend.CatchUpGUID(h.Item), PlaySessionId: "archive-session"}
	w := httptest.NewRecorder()
	if !i.catchUpTimeline(w, r, &frontend.Viewer{ID: 1}, body, true) || w.Code != 204 {
		t.Fatal("stop not accepted")
	}
	if !h.sent {
		t.Fatal("accepted stop could not reach remote worker after client disconnected")
	}
}

func TestDisconnectDuringExplicitStop(t *testing.T) {
	for _, tc := range []struct {
		name, path, body string
		report           bool
	}{
		{"timeline", "/Sessions/Playing/Stopped", `{"PlaySessionId":"session","PositionTicks":10000000}`, true},
		{"stream", "/LiveStreams/Close?liveStreamId=session", `{}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			reported, stopped := false, false
			sessions := frontendtest.Sessions{
				ReportFunc: func(work context.Context, _ frontend.SessionAccess, id string, report frontend.Timeline) error {
					cancel()
					if err := work.Err(); err != nil {
						return err
					}
					reported = id == "session" && report.Position == time.Second && report.State == "stopped"
					return nil
				},
				StopFunc: func(work context.Context, _ frontend.SessionAccess, id string) error {
					cancel()
					if err := work.Err(); err != nil {
						return err
					}
					stopped = id == "session"
					return frontend.ErrNotFound
				},
			}
			ident := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return &frontend.Viewer{ID: 1}, nil }}
			inst, err := (Jellyfin{MachineID: "test"}).Mount(t.Context(), frontend.Host{Identity: ident, Sessions: sessions})
			if err != nil {
				t.Fatal(err)
			}
			defer inst.Close(t.Context())
			w := httptest.NewRecorder()
			r := httptest.NewRequestWithContext(ctx, "POST", tc.path, strings.NewReader(tc.body))
			r.Header.Set("X-Emby-Token", "grant")
			inst.Handler().ServeHTTP(w, r)
			if ctx.Err() == nil || !stopped || reported != tc.report || w.Code != 204 {
				t.Fatalf("disconnect=%v final position saved=%v stopped=%v status=%d", ctx.Err(), reported, stopped, w.Code)
			}
		})
	}
}
