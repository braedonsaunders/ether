package studio

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/braedonsaunders/ether/internal/plugins"
)

func assertLiveTVHostResponse(t *testing.T, raw json.RawMessage, wantChannelsPage bool) {
	t.Helper()
	if wantChannelsPage {
		var page struct {
			Channels   []json.RawMessage `json:"channels"`
			NextCursor string            `json:"nextCursor"`
			Truncated  bool              `json:"truncated"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			t.Fatalf("decode channels page: %v (response %s)", err, raw)
		}
		if page.Channels == nil || len(page.Channels) != 0 || page.NextCursor != "" || page.Truncated {
			t.Fatalf("channels page = %+v, want empty page", page)
		}
		return
	}
	var sources []json.RawMessage
	if err := json.Unmarshal(raw, &sources); err != nil {
		t.Fatalf("decode sources: %v (response %s)", err, raw)
	}
	if sources == nil || len(sources) != 0 {
		t.Fatalf("sources = %v, want empty array", sources)
	}
}

func TestDevHostLiveTVResponsesUsePageShape(t *testing.T) {
	st, _, _ := newTestStudio(t)
	p, err := st.CreateProject(context.Background(), CreateProjectOptions{Template: "list", Name: "Live TV response test"})
	if err != nil {
		t.Fatal(err)
	}
	host := &devHost{s: st, projectID: p.ID}
	for _, tc := range []struct {
		name             string
		wantChannelsPage bool
	}{
		{name: "livetv.sources"},
		{name: "livetv.channels", wantChannelsPage: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := host.CallHost(context.Background(), tc.name, nil)
			if err != nil {
				t.Fatal(err)
			}
			assertLiveTVHostResponse(t, got, tc.wantChannelsPage)
		})
	}
}

func TestDryRunHostLiveTVResponsesUsePageShape(t *testing.T) {
	host := newDryRunHost(plugins.Manifest{}, plugins.Grants{}, nil, nil, ReplayDeps{})
	for _, tc := range []struct {
		name             string
		wantChannelsPage bool
	}{
		{name: "livetv.sources"},
		{name: "livetv.channels", wantChannelsPage: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := host.CallHost(context.Background(), tc.name, nil)
			if err != nil {
				t.Fatal(err)
			}
			assertLiveTVHostResponse(t, got, tc.wantChannelsPage)
		})
	}
}
