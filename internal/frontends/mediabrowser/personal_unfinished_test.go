package mediabrowser

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// The first folder list after a start is made while rows are still being read. It waits
// for them, and then it is whole. When they take too long, it has the ones that are ready
// and says that it isn't whole, for a viewer with limits too, and the next list is whole.
func TestFirstFolderListOfUnfinishedRows(t *testing.T) {
	defer func(d time.Duration) { personalListWait = d }(personalListWait)
	films, series := homeFolderRow("home.films", "Trending Films"), homeFolderRow("home.series", "Trending Series")
	for _, surface := range []frontend.Frontend{Jellyfin{MachineID: "test"}, Emby{MachineID: "test"}} {
		for _, viewer := range []string{"ada", "ada-limited"} {
			for _, late := range []bool{false, true} {
				s := newHomeFolderServer(t, surface, frontend.Host{PageFreshness: func() frontend.PageFreshness { return frontend.PageFreshness{} }})
				s.setRows(true, films)
				personalListWait = time.Hour
				if late {
					personalListWait = 0
				} else {
					rows, builds := s.RowsFunc, 0
					s.RowsFunc = func(ctx context.Context, req frontend.RowRequest) ([]frontend.Row, error) {
						out, err := rows(ctx, req)
						if builds++; builds == 1 {
							s.setRows(false, films, series)
						}
						return out, err
					}
				}
				// The missing row is made by work that stands back while somebody waits for a
				// page: it is ready once this page no longer counts as one.
				waits := true
				ctx := frontend.WithWaitingCount(t.Context(), func() func() {
					waits = false
					frontend.HomeWorkSettled()
					return func() { waits = true }
				})
				if late {
					ctx = t.Context()
				}
				w := s.getCtx(ctx, viewer, "/UserViews")
				if !waits {
					t.Errorf("%T, %s: the page doesn't count any more", surface, viewer)
				}
				body := w.Body.String()
				if w.Code != http.StatusOK || !strings.Contains(body, "Trending Films") || !strings.Contains(body, "Movies") || strings.Contains(body, "Trending Series") == late {
					t.Errorf("%T, %s, late %t: %d %.300s", surface, viewer, late, w.Code, body)
				}
				if told := w.Header().Get("X-Ether-Home-Partial") == "1" && w.Header().Get("Cache-Control") == "no-store"; told != late {
					t.Errorf("%T, %s, late %t: says that it isn't whole: %t", surface, viewer, late, told)
				}
				if !late {
					continue
				}
				// Asked again at once, it is as good as before.
				if w := s.get(viewer, "/UserViews"); !strings.Contains(w.Body.String(), "Trending Films") || w.Header().Get("X-Ether-Home-Partial") != "1" {
					t.Errorf("%T, %s: asked again: %.300s", surface, viewer, w.Body.String())
				}
				s.setRows(false, films, series)
				frontend.HomeWorkSettled()
				if w := s.get(viewer, "/UserViews"); !strings.Contains(w.Body.String(), "Trending Series") || w.Header().Get("X-Ether-Home-Partial") != "" {
					t.Errorf("%T, %s: the next list: %.300s", surface, viewer, w.Body.String())
				}
			}
		}
	}
}

// A build that takes longer than a request may last doesn't refuse the list.
func TestFirstFolderListIsNeverRefused(t *testing.T) {
	s := newHomeFolderServer(t, Jellyfin{MachineID: "test"}, frontend.Host{PageFreshness: func() frontend.PageFreshness { return frontend.PageFreshness{} }})
	s.hold()
	ctx, cancel := context.WithTimeout(t.Context(), personalListSpare+time.Millisecond)
	defer cancel()
	w := s.getCtx(ctx, "ada", "/UserViews")
	if body := w.Body.String(); w.Code != http.StatusOK || !strings.Contains(body, "Movies") || w.Header().Get("X-Ether-Home-Partial") != "1" {
		t.Errorf("list: %d %v %.300s", w.Code, w.Header(), body)
	}
}
