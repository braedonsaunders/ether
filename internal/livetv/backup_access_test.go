package livetv

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// An automatic backup is another channel's picture: whoever may not watch that
// channel gets it neither at a press, nor on a recovery, nor from its archive,
// nor by joining somebody who may. Whoever may watch both keeps the backup.
func TestAnAutomaticBackupNeedsItsOwnChannelsAccess(t *testing.T) {
	now := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	var primaryDown atomic.Bool
	packet := make([]byte, tsPacket)
	copy(packet, []byte{0x47, 0x1f, 0xff, 0x10})
	picture := bytes.Repeat(packet, 64)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if primaryDown.Load() && strings.HasPrefix(r.URL.Path, "/north/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(picture)
	}))
	defer up.Close()
	logs := &lockedBuffer{}
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(logs.String())
		}
	})
	s := testService(t, Options{Sealer: upgradedSealer(t), Now: func() time.Time { return now }, Transcoder: &archiveTestTranscoder{},
		Logger: slog.New(slog.NewTextHandler(logs, nil))})
	ctx := t.Context()
	for source, attrs := range map[string]string{"north": "", "south": ` catchup="default" catchup-days="2" catchup-source="` + up.URL + `/south/archive.ts?start={utc}"`} {
		if _, err := s.ImportSource(ctx, Source{ID: source, Name: source, MaxConnections: 8, Playlist: "#EXTM3U\n#EXTINF:-1 tvg-id=\"sport1.example\"" + attrs + ",Sport 1\n" + up.URL + "/" + source + "/live.ts\n"}); err != nil {
			t.Fatal(err)
		}
	}
	channels, err := s.Channels(ctx)
	if err != nil || len(channels) != 2 {
		t.Fatal(err, len(channels))
	}
	i := slices.IndexFunc(channels, func(c Channel) bool { return c.SourceID == "north" })
	open, other := channels[i], channels[1-i]
	owner, viewer := &core.User{ID: 1, IsOwner: true}, &core.User{ID: 5}
	tune := func(u *core.User) (SessionInfo, error) {
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		return s.Tune(ctx, u, open.ID, core.ClientCaps{ClientID: "tv-" + string(rune('a'+u.ID))})
	}
	restrict := func(restricted bool) {
		t.Helper()
		p := Policy{UserID: viewer.ID}
		if restricted {
			p.Restricted, p.Channels = true, []string{open.ID}
		}
		if err := s.SavePolicy(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	replay := func(u *core.User) error {
		_, err := s.StartCatchUp(ctx, u, CatchUpRequest{ChannelID: open.ID, Start: now.Add(-time.Hour), Duration: time.Minute}, core.ClientCaps{Protocol: "plex", ClientID: "archive-test"}, "")
		return err
	}

	// Both channels are open to the viewer: the backup is there.
	info, err := tune(viewer)
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	watching := s.sessions[info.ID]
	s.mu.Unlock()
	backups := func() int {
		watching.mu.Lock()
		c := watching.info.Channel
		watching.mu.Unlock()
		return len(s.orderedSourceCandidates(c)) - 1
	}
	if backups() != 1 {
		t.Fatal("an open channel lost its backup")
	}
	if err := replay(viewer); err != nil {
		t.Fatal(err)
	}
	// Taken away while watching: a recovery no longer gets it.
	restrict(true)
	if backups() != 0 {
		t.Fatal("a recovery reopens a backup the viewer may no longer watch")
	}
	if err := replay(viewer); err == nil {
		t.Fatal("catch-up plays the archive of a channel the viewer may not watch")
	}
	if err := replay(owner); err != nil {
		t.Fatal(err)
	}
	if err := s.Stop(ctx, info.ID, viewer); err != nil {
		t.Fatal(err)
	}

	primaryDown.Store(true)
	theirs, err := tune(owner)
	if err != nil || theirs.ActiveSourceID == "" {
		t.Fatal("the owner is not served by the backup", err)
	}
	if _, err := tune(viewer); err == nil {
		t.Fatalf("a viewer without access to %q is given its picture", other.Name)
	}
	restrict(false)
	again, err := tune(viewer)
	if err != nil {
		t.Fatal("the backup stays closed after access was given", err)
	}
	if again.Channel.audience != theirs.Channel.audience {
		t.Fatal("viewers with the same access don't share")
	}
	restrict(true)
	// The session's answer carries no inputs; the server's own channel does.
	full, err := s.Channel(ctx, open.ID)
	if err != nil {
		t.Fatal(err)
	}
	if s.backupAudience(viewer, channelPINGrant{}, full) == theirs.Channel.audience {
		t.Fatal("viewers with different access share one output")
	}
}

// Output that viewers share, and the hand-off to it, keep to the same rule.
func TestAnAutomaticBackupStaysInItsViewersOutput(t *testing.T) {
	s := testService(t, Options{})
	acquire := func(id, audience string) *ownedLease {
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		ss := &session{info: SessionInfo{ID: id, Channel: Channel{ID: "sport", Kind: "iptv", Enabled: true, audience: audience}}, ctx: ctx, cancel: cancel}
		lease := s.acquirePassthrough(ctx, ss)
		t.Cleanup(lease.close)
		return lease
	}
	open, also, closed := acquire("a", ""), acquire("b", ""), acquire("c", "other")
	if open.passthrough != also.passthrough || open.passthrough == closed.passthrough {
		t.Fatal("viewers with other access share one passthrough")
	}

	h, direct := directHandoffSession(t)
	ctx := t.Context()
	if _, err := h.ImportSource(ctx, Source{ID: "two", Name: "two", Playlist: "#EXTM3U\n#EXTINF:-1,Two\nhttps://two.invalid/play\n"}); err != nil {
		t.Fatal(err)
	}
	cs, err := h.Channels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	donor := cs[slices.IndexFunc(cs, func(c Channel) bool { return c.SourceID == "two" })]
	direct.info.Channel.StreamSources = append(direct.info.Channel.StreamSources, StreamSource{ID: "auto-two", AutoFrom: donor.ID, Enabled: true, URL: donor.StreamURL})
	if err := h.SavePolicy(ctx, Policy{UserID: 5, Restricted: true, Channels: []string{direct.info.Channel.ID}}); err != nil {
		t.Fatal(err)
	}
	direct.user = core.User{ID: 5}
	direct.inputSource = direct.info.Channel.StreamSources[len(direct.info.Channel.StreamSources)-1]
	known := &core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1280, Height: 720, FrameRate: 50}, {Type: "audio", Codec: "ac3"}}}
	if _, err := h.steadyHandoff(ctx, direct, known); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatal("a backup the viewer may not watch was handed to a shared output:", err)
	}
}
