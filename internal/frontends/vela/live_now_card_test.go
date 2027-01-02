package vela

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

func TestLiveNowChannelCardCarriesLogoAndEpisodeTitle(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Minute)
	grants := frontendtest.ImageGrants{
		IssueFunc: func(_ context.Context, req frontend.ImageGrantRequest) (string, error) {
			return "grant-" + req.Channel + "-" + string(req.Image.Kind), nil
		},
	}
	inst := &instance{host: frontend.Host{ImageGrants: grants}}
	r := httptest.NewRequest("GET", "/vela/v0/rows", nil)
	viewer := &frontend.Viewer{ID: 1}

	row := frontend.Row{
		ID:      "live-now",
		Title:   "Live now",
		Purpose: "live",
		Entries: []frontend.RowEntry{
			{
				Kind: frontend.RowEntryLiveChannel,
				LiveChannel: &frontend.RowLiveChannel{
					ID:     "usa",
					Number: "1",
					Name:   "USA Network",
					Images: []frontend.Image{{Kind: frontend.ImageChannel, Path: "usa-logo", Tag: "t1"}},
					Current: &frontend.RowProgramme{
						ID:           "p1",
						Title:        "Premier League Soccer",
						EpisodeTitle: "Brighton & Hove Albion vs. Manchester United",
						Summary:      "Live match coverage",
						Start:        now,
						End:          now.Add(2 * time.Hour),
					},
				},
			},
			{
				Kind: frontend.RowEntryLiveChannel,
				LiveChannel: &frontend.RowLiveChannel{
					ID:     "cbs",
					Number: "2",
					Name:   "CBS",
					Current: &frontend.RowProgramme{
						ID:           "p2",
						Title:        "CBS Saturday Morning",
						EpisodeTitle: "cbs saturday morning",
						Start:        now,
						End:          now.Add(2 * time.Hour),
					},
				},
			},
		},
	}

	wire, err := inst.rowWire(r, viewer, "token", row, 0, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	items := wire["items"].([]object)
	if len(items) != 2 {
		t.Fatalf("items len = %d, want 2", len(items))
	}

	usa := items[0]["channel"].(object)
	current := usa["current"].(object)
	if current["title"] != "Premier League Soccer" {
		t.Fatalf("title = %v, want Premier League Soccer", current["title"])
	}
	if current["episodeTitle"] != "Brighton & Hove Albion vs. Manchester United" {
		t.Fatalf("episodeTitle = %v, want Brighton & Hove Albion vs. Manchester United", current["episodeTitle"])
	}
	if current["summary"] != "Live match coverage" {
		t.Fatalf("summary = %v, want Live match coverage", current["summary"])
	}
	art := usa["artwork"].([]object)
	hasLogo := false
	for _, img := range art {
		if img["kind"] == "logo" {
			hasLogo = true
		}
	}
	if !hasLogo {
		t.Fatalf("expected logo artwork on channel card, got %v", art)
	}

	cbs := items[1]["channel"].(object)
	cbsCurrent := cbs["current"].(object)
	if _, hasDup := cbsCurrent["episodeTitle"]; hasDup {
		t.Fatalf("expected duplicate episodeTitle to be omitted, got %v", cbsCurrent)
	}
}
