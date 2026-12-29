package debrid

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

// TestKeepObservationPages: an item that comes again in the same reading, on its
// page or on another, in whatever place, counts as failed only when every row of it
// says so. A pager that drops a row or replaces one hides none. Every service
// that pages is here.
func TestKeepObservationPages(t *testing.T) {
	words := func(good, failed, transfer string) map[string]string {
		return map[string]string{"good": good, "failed": failed, "transfer": transfer}
	}
	for _, p := range []struct {
		kind, list, row string // row takes the id, the hash and the state
		size            int    // rows on a page
		overlap         int    // of them again on the next one
		states          map[string]string
		places          []string
	}{
		{config.DebridRealDebrid, `[%s]`, `{"id":"%d","hash":"%s","status":"%s"}`, rdListPage, 1, words("downloaded", "dead", "downloading"), []string{"on the same page", "where the pages join", "further on", "final look at the head"}},
		{config.DebridTorBox, `{"success":true,"data":[%s]}`, `{"id":%d,"hash":"%s",%s}`, 1000, 50, words(`"download_state":"cached","download_present":true,"download_finished":true`,
			`"download_state":"expired","download_finished":true`, `"download_state":"downloading"`), []string{"on the same page", "where the pages join", "further on"}},
		{config.DebridTorrin, `[%s]`, `{"id":"%d","info_hash":"%s","status":"%s","created_at":"2026-01-02T03:04:05Z"}`, 50, 0, words("complete", "evicted", "downloading"), []string{"on the same page", "where the pages join", "further on"}},
	} {
		for _, place := range p.places {
			item := 1
			if place == "where the pages join" {
				item = p.size
			}
			hash := func(i int) string { return fmt.Sprintf("%040x", i) }
			for _, again := range []struct{ name, hash, state string }{
				{"the same row", hash(item), "failed"},
				{"another state", hash(item), "transfer"},
				{"finished", hash(item), "good"},
				{"no hash", "", "failed"},
				{"no hash, another state", "", "transfer"},
				{"another hash", hash(9999), "failed"},
				{"a state nobody knows", hash(item), ""},
			} {
				t.Run(p.kind+"/"+place+"/"+again.name, func(t *testing.T) {
					total := p.size + 2
					if place == "further on" {
						total++
					}
					s, _ := obsServiceH(t, []string{p.kind}, func(_ string, r *http.Request) (int, string, http.Header) {
						if r.URL.Path == tbQueuePath {
							return 200, "", nil
						}
						q := r.URL.Query()
						limit, _ := strconv.Atoi(q.Get("limit"))
						second := q.Get("before_id") != "" || q.Get("offset") != "" && q.Get("offset") != "0"
						row := func(i int) string {
							h, state := hash(i), "good"
							if i == item {
								if state = "failed"; second && place != "final look at the head" || limit == 1 && place == "final look at the head" {
									h, state = again.hash, again.state
								}
							}
							return fmt.Sprintf(p.row, i, h, p.states[state])
						}
						from, to := 1, min(p.size, limit)
						if second {
							from, to = p.size-p.overlap+1, p.size+2
						}
						var rows []string
						if second && p.overlap == 0 && place == "where the pages join" {
							rows = append(rows, row(item))
						}
						for i := from; i <= to; i++ {
							rows = append(rows, row(i))
						}
						if !second && limit > 1 && place == "on the same page" {
							rows[2] = strings.Replace(row(item), hash(item), again.hash, 1)
							rows[2] = strings.Replace(rows[2], p.states["failed"], p.states[again.state], 1)
						}
						if second && place == "further on" {
							rows = append(rows, row(item))
						}
						return 200, fmt.Sprintf(p.list, strings.Join(rows, ",")), http.Header{"X-Total-Count": {fmt.Sprint(total)}}
					})
					o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
					i := slices.IndexFunc(o.Rows, func(r ObservedItem) bool { return r.ID == fmt.Sprint(item) })
					if failed := i >= 0 && o.ShowsFailed(o.Rows[i]); failed && again.name != "the same row" {
						t.Errorf("counts as failed: %+v, %v", o.Rows[i], o.Err)
					} else if !failed && again.name == "the same row" && !(p.kind == config.DebridRealDebrid && place == "further on") {
						t.Errorf("does not count: coverage %v, %v", o.Coverage, o.Err) // Real-Debrid drops a list with an id twice
					}
				})
			}
		}
	}
}
