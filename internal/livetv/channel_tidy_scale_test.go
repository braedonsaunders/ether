package livetv

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// Benchmark the actual owner route's work on a warm imported lineup,
// including first use, an edited group and warm medians. No provider traffic.
func BenchmarkTidyGroups(b *testing.B) {
	benchmarkTidyGroups(b, false)
}

// Use a separate test process per database mode for independent RSS peaks.
func BenchmarkTidyFile(b *testing.B) {
	benchmarkTidyGroups(b, true)
}

func benchmarkTidyGroups(b *testing.B, file bool) {
	for _, size := range []int{1000, 50000, 200000} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			ctx := b.Context()
			var db *sql.DB
			if file {
				var err error
				if url := os.Getenv(store.TestPostgresEnv); url != "" {
					db, err = store.OpenTestPostgres(ctx, url)
				} else {
					db, err = store.Open(ctx, b.TempDir())
				}
				if err != nil {
					b.Fatal(err)
				}
				defer db.Close()
			} else {
				db = store.OpenTest(b)
			}
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				b.Fatal(err)
			}
			defer tx.Rollback()
			stmt, err := tx.PrepareContext(ctx, "INSERT INTO livetv_channels(id,data) VALUES(?,?)")
			if err != nil {
				b.Fatal(err)
			}
			defer stmt.Close()
			if _, err := tx.ExecContext(ctx, "INSERT INTO livetv_guide_channels(source_id,guide_id,name,logo,names) VALUES('local','willow','Willow','https://img.invalid/w.png','[]')"); err != nil {
				b.Fatal(err)
			}
			for n := 0; n < size; n++ {
				c := Channel{ID: fmt.Sprintf("slot-%06d", n), Number: strconv.Itoa(n + 1), Name: fmt.Sprintf("UK| Willow %d HD", n+1), Kind: "iptv", SourceID: "local", Group: strconv.Itoa(n / 250), Enabled: true}
				if n >= size-20000 && size > 20000 {
					c.Group = "large"
				}
				if n%250 == 0 {
					c.GuideID = "willow"
				}
				raw, err := json.Marshal(c)
				if err != nil {
					b.Fatal(err)
				}
				if _, err = stmt.ExecContext(ctx, c.ID, string(raw)); err != nil {
					b.Fatal(err)
				}
			}
			if err = tx.Commit(); err != nil {
				b.Fatal(err)
			}
			s, err := New(Options{DB: db})
			if err != nil {
				b.Fatal(err)
			}
			defer s.Close()
			ids := make([]string, 100)
			for i := range ids {
				ids[i] = fmt.Sprintf("slot-%06d", i)
			}
			now := time.Now()
			for _, state := range []string{"off", "on"} {
				if state == "on" {
					groups, err := s.tidyGroups(ctx)
					if err != nil {
						b.Fatal(err)
					}
					req := tidyDraft{tidyPolicy: tidyPolicy{Groups: groups}, Limit: 100}
					_, err = s.tidyChannels(ctx, req, false)
					if err != nil {
						b.Fatal(err)
					}

					if _, err = s.tidyChannels(ctx, req, true); err != nil {
						b.Fatal(err)
					}
				}
				s.lineupMu.Lock()
				s.lineupRev = -1
				s.lineupIndex = nil
				s.tidyIndex.Store(nil)
				s.lineupMu.Unlock()
				start := time.Now()
				if _, err := s.channelSummaries(ctx); err != nil {
					b.Fatal(err)
				}
				elapsed := time.Since(start)
				var projection time.Duration
				if labels := s.tidyIndex.Load(); labels != nil {
					projection = labels.buildTime
				}
				b.Logf("%d %s restart=%v labels=%v remaining=%v peak=%.1f", size, state, elapsed, projection, elapsed-projection, tidyRSS("VmHWM:"))
				for j, op := range []string{"direct", "guide", "large", "list", "hit", "miss", "sort"} {
					// Touch one raw label outside the requested page. Each operation
					// sees a real epoch change and can reuse the previous evidence.
					changedID := fmt.Sprintf("slot-%06d", size-1)
					if op != "large" {
						changedID = "slot-000200"
					}
					var data []byte
					if err := db.QueryRowContext(ctx, "SELECT data FROM livetv_channels WHERE id=?", changedID).Scan(&data); err != nil {
						b.Fatal(err)
					}
					var changed Channel
					if err := json.Unmarshal(data, &changed); err != nil {
						b.Fatal(err)
					}
					changed.Name = fmt.Sprintf("UK| Aspen %d %s HD", j, state)
					data, err = json.Marshal(changed)
					if err != nil {
						b.Fatal(err)
					}
					if _, err := db.ExecContext(ctx, "UPDATE livetv_channels SET data=? WHERE id=?", string(data), changedID); err != nil {
						b.Fatal(err)
					}
					var samples []time.Duration
					for turn := 0; turn <= 20; turn++ {
						if turn == 1 {
							if _, err := s.channelSummaries(ctx); err != nil {
								b.Fatal(err)
							}
						}
						q, stats := store.WithQueryStats(ctx)
						start := time.Now()
						switch op {
						case "guide":
							_, err = s.GuideForChannels(q, ownerUser(), now, now.Add(time.Hour), ids)
						case "large":
							_, err = s.DisplayChannel(q, changedID)
						case "direct":
							var c Channel
							c, err = s.DisplayChannel(q, ids[0])
							if err == nil && c.Logo != "" {
								b.Fatal("guide logo", state, c.Logo)
							}
							if err == nil && (c.Name == "Willow 1") != (state == "on") {
								b.Fatal(state, c.Name)
							}
						default:
							query := ChannelPageQuery{Limit: 100}
							switch op {
							case "hit":
								query.Q = "willow 45"
							case "miss":
								query.Q = "rolling hills"
							case "sort":
								query.Sort = "name"
							}
							_, err = s.ChannelPage(q, query)
						}
						elapsed := time.Since(start)
						if err != nil {
							b.Fatal(op, err)
						}
						if turn == 0 {
							b.Logf("%d %s %s cold=%.2fms q=%d w=%d peak=%.1f", size, state, op, float64(elapsed.Microseconds())/1000, stats.Queries(), stats.Writes(), tidyRSS("VmHWM:"))
						} else {
							samples = append(samples, elapsed)
						}
					}
					slices.Sort(samples)
					var rebuilt int
					if l := s.tidyIndex.Load(); l != nil {
						rebuilt = l.rebuilt
					}
					b.Logf("%d %s %s warm median=%v groups rebuilt=%d", size, state, op, (samples[9]+samples[10])/2, rebuilt)
				}
				// Attribute only live heap here. VmHWM above includes SQLite and
				// garbage left over between reads and is a process high-water mark.
				runtime.GC()
				var mem runtime.MemStats
				runtime.ReadMemStats(&mem)
				b.Logf("%d %s live heap %.1fMiB after collection, process peak %.1fMiB", size, state, float64(mem.HeapAlloc)/(1<<20), tidyRSS("VmHWM:"))
				runtime.KeepAlive(s)
			}
		})
	}
}

// On Linux this is the kernel's high-water mark of the entire test
// process, including database setup, Go runtime and the warm snapshot.
func tidyRSS(key string) float64 {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[0] == key && fields[2] == "kB" {
			n, _ := strconv.ParseFloat(fields[1], 64)
			return n / 1024
		}
	}
	return 0
}
