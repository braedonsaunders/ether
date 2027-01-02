package app

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/nodewire"
)

// Exercise real tune admission while the test controls the scheduler's claims.
func manualRecorder(o livetv.Options) livetv.Options {
	o.WorkAllowed = func() bool { return false }
	o.AdmitWork = func(ctx context.Context) (context.Context, func(), error) { return ctx, func() {}, nil }
	return o
}

func TestLiveCardRecordingFirst(t *testing.T) {
	ctx := t.Context()
	base := setupTestAppConfigured(t, true, Options{}, func(c *config.Config) { c.Server.InternalAddress = "https://127.0.0.1" })
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	dir := t.TempDir()
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var cancelWait atomic.Bool
	newTimer := func(d time.Duration) *time.Timer {
		if cancelWait.Swap(false) {
			cancel()
		}
		return time.NewTimer(d)
	}
	s, err := livetv.New(manualRecorder(livetv.Options{NewTimer: newTimer, DB: base.db, Sealer: base.cfg, Now: clock, Node: "one", Clustered: func() bool { return true }, DVR: func() livetv.DVRSettings { return livetv.DVRSettings{Dir: dir} }}))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.ImportSource(ctx, livetv.Source{ID: "only", Name: "Only", LoginPool: true, MaxConnections: 1, Playlist: "#EXTM3U\n#EXTINF:-1,A\nhttp://127.0.0.1:1/a\n#EXTINF:-1,B\nhttp://127.0.0.1:1/b\n"}); err != nil {
		t.Fatal(err)
	}
	channels, err := s.Channels(ctx)
	if err != nil || len(channels) != 2 {
		t.Fatal(err, channels)
	}
	nodes := []cluster.Node{cardMember(t, "one", true), cardMember(t, "two", false)}
	nodes[0].Caps.LiveTVRecorder = s.RecorderTag()
	nodes[1].Caps.LiveTVRecorder = "peer"
	a := cardServer(t, base, "one", func() []cluster.Node { return nodes })
	a.livetv = s
	a.deployment.guard = &nodewire.Guard{}
	a.deployment.protocol.Store(1)
	a.transcoder = newTestTranscodeManagerForNodeControl(t, true)
	a.deployment.workerPorts.Probed(nodes[1].ID, nodes[1].Incarnation, nodes[1].InternalAddress, time.Now(), true)
	if a.placeRecordings(nodes[:1]) {
		t.Error("lone server changed")
	}
	nodes[0].Caps.HardwareEncoderWorking = false
	if !a.placeRecordings(nodes) {
		t.Error("servers without a card don't put a recording with its viewer")
	}
	nodes[0].Caps.HardwareEncoderWorking = true
	if takesLiveTune(nodes, nodes[1]) {
		t.Error("a server without a card takes a tune beside one with")
	}
	nodes[0].Draining = true
	if !takesLiveTune(nodes, nodes[1]) {
		t.Error("nobody takes a tune while the card drains")
	}
	nodes[0].Draining = false
	st := dvr.NewStore(base.db, clock)
	job := dvr.Job{UserID: 1, Programme: dvr.Programme{ChannelID: channels[0].ID, Start: now, End: now.Add(time.Hour)}}
	if err := st.InsertJob(ctx, &job); err != nil {
		t.Fatal(err)
	}
	press := func(id string) error {
		_, _, err, handled := a.routeLiveTune(ctx, &core.User{ID: 2}, id, nil, core.ClientCaps{ClientID: "tv"}, "client")
		if !handled {
			return nil
		}
		return err
	}
	if err := press(channels[1].ID); !errors.Is(err, livetv.ErrProviderBusy) {
		t.Errorf("viewer could take the last line during recording admission: %v", err)
	}

	channel := channels[0].ID
	if got := a.preferredRecorder(ctx, channel, livetv.PreferRecorderCard); got != "one" {
		t.Errorf("idle card preference %q", got)
	}
	if got := a.preferredRecorder(ctx, channel, livetv.RequireRecorderInput); got != "" {
		t.Errorf("handoff chose a card without the input %q", got)
	}
	nodes[1].Caps.LiveTVInputs = []string{livetv.ViewerRoute("channel", channel)}
	if got := a.preferredRecorder(ctx, channel, livetv.PreferRecorderCard); got != "two" {
		t.Errorf("watching peer preference %q", got)
	}
	if got := a.recordingTarget(ctx, channel, livetv.RequireRecorderInput); got != "two" {
		t.Errorf("missing peer with viewer %q", got)
	}
	nodes[1].Caps.LiveTVInputs = []string{s.SingleLineHint(ctx, channel)}
	if got := a.preferredRecorder(ctx, channel, livetv.PreferRecorderCard); got != "two" {
		t.Errorf("one-line peer preference %q", got)
	}
	if got := a.preferredRecorder(ctx, channel, livetv.RequireRecorderChannel); got != "" {
		t.Errorf("would move a partial to a different channel: %q", got)
	}
	nodes[1].Draining = true
	if got := a.preferredRecorder(ctx, channel, livetv.PreferRecorderCard); got != "one" {
		t.Errorf("draining peer selected %q", got)
	}
	nodes[1].Draining = false
	nodes[1].Caps.LiveTVInputs = nil
	nodes[1].Caps.LiveTVRecorder = ""
	if got := a.preferredRecorder(ctx, channel, livetv.PreferRecorderCard); got != "" {
		t.Errorf("placement during rollout %q", got)
	}
	if err := press(channels[1].ID); err != nil {
		t.Errorf("changed mixed version behavior: %v", err)
	}
	nodes[1].Caps.LiveTVRecorder = "peer"
	if tag, reserved := s.RecordingRoute(ctx, channel); tag != "" || !reserved {
		t.Errorf("advertised before claim: %q %v", tag, reserved)
	}
	lease, err := st.ClaimLease(ctx, job.ID, "holder", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	nodes[0].Caps.LiveTVRecorder = livetv.ViewerRoute("recorder", "holder")
	if tag, reserved := s.RecordingRoute(ctx, channel); tag != nodes[0].Caps.LiveTVRecorder || !reserved {
		t.Errorf("missing claimed recorder: %q %v", tag, reserved)
	}
	if !a.admitCardTune(ctx, liveTVWorkRequest{ID: channel, RecordingOnly: true, WaitForInput: true}) {
		t.Error("worker declined a viewer before the recording could open its input")
	}
	cancelWait.Store(true)
	_, _, err, handled := a.routeLiveTune(cancelCtx, &core.User{ID: 2}, channel, nil, core.ClientCaps{ClientID: "tv"}, "client")
	if !handled || !errors.Is(err, context.Canceled) {
		t.Errorf("same-channel press did not wait for input until canceled: %v", err)
	}
	if err := press(channel); !errors.Is(err, livetv.ErrProviderBusy) {
		t.Errorf("viewer passed a starting recorder: %v", err)
	}
	// The padded start passed long ago, but this lease is still live.
	job.PrePad = 5 * time.Minute
	if err := st.UpdateJob(ctx, &job); err != nil {
		t.Fatal(err)
	}
	if tag, reserved := s.RecordingRoute(ctx, channel); tag == "" || !reserved {
		t.Error("forgot the claimed recording after the start window")
	}
	if err := st.ReleaseClaim(ctx, lease); err != nil {
		t.Fatal(err)
	}
	for _, status := range []dvr.JobStatus{dvr.JobScheduled, dvr.JobRecording, dvr.JobConflict} {
		job.Status = status
		if status == dvr.JobConflict {
			job.PrePad = 0 // even at start, a conflict does not take a line
		}
		if err := st.UpdateJob(ctx, &job); err != nil {
			t.Fatal(err)
		}
		if tag, reserved := s.RecordingRoute(ctx, channel); tag != "" || reserved {
			t.Errorf("%s without a lease held a line: %q %v", status, tag, reserved)
		}
		if err := press(channels[1].ID); err != nil {
			t.Errorf("%s blocked another channel: %v", status, err)
		}
	}
	job.Status, job.PrePad = dvr.JobRecording, time.Minute
	if err := st.UpdateJob(ctx, &job); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ClaimLease(ctx, job.ID, "gone", -time.Minute); err != nil {
		t.Fatal(err)
	}
	if tag, reserved := s.RecordingRoute(ctx, channel); tag != "" || reserved {
		t.Errorf("expired database lease held a line: %q %v", tag, reserved)
	}
}
