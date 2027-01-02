package playback

import (
	"context"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A remembered local file is used only while the viewer may open its library.
func TestRememberedLocalFileFollowsLibraryAccess(t *testing.T) {
	for _, held := range []string{"stored", "in memory"} {
		t.Run(held, func(t *testing.T) {
			ctx := context.Background()
			db := store.OpenTest(t)
			rs, err := newResumeStore(db, payloadTempDir(t))
			if err != nil {
				t.Fatal(err)
			}
			profile := core.QualityProfile{Name: "1080p", MaxHeight: 1080}
			asked := 0
			m := &Manager{
				log:    slog.New(slog.DiscardHandler),
				now:    time.Now,
				resume: rs,
				deps: Deps{
					SelectProfile: func(core.ClientCaps, *core.User, string) core.QualityProfile { return profile },
					Resolver:      &gateResolver{},
					ClosedFiles: func(_ context.Context, u *core.User, guids []string) map[string]bool {
						asked++
						closed := map[string]bool{}
						for _, guid := range guids {
							closed[guid] = !slices.Contains(u.AllowedLibraries, 40)
						}
						return closed
					},
				},
			}
			key := core.MovieKey(550)
			caps := core.ClientCaps{}
			facts := core.MediaInfo{Container: "mkv", Size: 8000, Duration: time.Hour, Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080},
				{Index: 1, Type: "audio", Codec: "aac", Language: "en", Channels: 2},
			}}
			rec := resumeRecord{
				userID: 1, key: key, profile: profileKey(profile), size: facts.Size, duration: facts.Duration, updatedAt: time.Now(),
				release: core.Release{ID: "local:file", GUID: "local-file:7", Protocol: "direct", Size: facts.Size, Name: "Film.1080p.mkv"},
			}
			nzb := []byte("local payload")
			if err := rs.putWithProbe(ctx, rec, nzb, nil, facts); err != nil {
				t.Fatal(err)
			}
			if held == "in memory" {
				rs.noteLive(rec, nzb, &probeCache{releaseID: rec.release.ID, info: facts, nzbHash: nzbHash(nzb)})
			}

			used := func(user *core.User) map[string]bool {
				got := map[string]bool{}
				_, _, got["page tracks"] = m.ResumedTracks(ctx, user, key, caps)
				point, err := m.ResumeFor(ctx, user, key, caps)
				if err != nil {
					t.Fatal(err)
				}
				got["resume point"] = point != nil
				got["Play"] = m.resumeResolution(ctx, user, key, profile, caps, "") != nil
				badge, err := m.ObservedMediaInfo(ctx, user, key)
				if err != nil {
					t.Fatal(err)
				}
				got["badge"] = badge != nil
				badges, err := m.ObservedMediaInfoMany(ctx, user, []core.RatingKey{key})
				if err != nil {
					t.Fatal(err)
				}
				got["page badges"] = badges[key] != nil
				_, keys := m.PreloadResumes(ctx, user, []core.RatingKey{key})
				got["preloaded page"] = len(keys) == 1
				return got
			}
			expect := func(who string, user *core.User, want bool) {
				t.Helper()
				for what, got := range used(user) {
					if got != want {
						t.Errorf("%s: %s uses the remembered file = %t, want %t", who, what, got, want)
					}
				}
			}
			expect("with the library", &core.User{ID: 1, AllowedLibraries: []core.LibraryID{1, 40}}, true)
			expect("without the library", &core.User{ID: 1, AllowedLibraries: []core.LibraryID{1}}, false)
			expect("with access again", &core.User{ID: 1, AllowedLibraries: []core.LibraryID{1, 40}}, true)
			asked = 0
			expect("with every library", &core.User{ID: 1}, true)
			if asked != 0 {
				t.Error("a viewer with every library was asked about files")
			}
		})
	}
}
