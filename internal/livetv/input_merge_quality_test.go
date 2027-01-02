package livetv

import "testing"

// A provider labels its 1080p feeds "4K" and its 720p ones "HD". Renaming an
// input with its real resolution puts it where it belongs.
func TestMergedInputsRankByTheOwnersCorrectedName(t *testing.T) {
	channel := func(id, name string) Channel {
		return Channel{ID: id, Kind: "iptv", Name: name, StreamURL: "https://tv.invalid/" + id}
	}
	target := channel("own", "TF1")
	target.Enabled = true
	target.InputMerge = &ChannelInputMerge{Match: "any", Rules: []OwnerGroupRule{{Field: "name", Op: "startsWith", Value: "FR: TF1"}}}
	cs := []Channel{target, channel("a", "FR: TF1 4K"), channel("b", "FR: TF1 HD"), channel("c", "FR: TF1 HEVC")}
	order := func() []string {
		var out []string
		for _, src := range cs[0].StreamSources {
			out = append(out, src.URL[len("https://tv.invalid/"):])
		}
		return out
	}
	reconcileChannelInputMerges(cs, nil, func(string, StreamSource) int { return 0 })
	if got := order(); len(got) != 4 || got[0] != "a" {
		t.Fatalf("order by provider names = %v", got)
	}
	corrected := map[string]string{"own": "TF1 1080p25", "a": "TF1 720p", "b": "TF1 480p", "c": "TF1 1080p50"}
	for i := range cs[0].StreamSources {
		src := &cs[0].StreamSources[i]
		src.Name = corrected[src.URL[len("https://tv.invalid/"):]]
		if src.MergedFrom != "" {
			src.MergedName = src.Name
		}
	}
	reconcileChannelInputMerges(cs, nil, func(string, StreamSource) int { return 0 })
	if got := order(); len(got) != 4 || got[0] != "c" || got[1] != "own" || got[2] != "a" || got[3] != "b" {
		t.Fatalf("order by corrected names = %v", got)
	}
}

func TestStatedFrameRate(t *testing.T) {
	for name, want := range map[string]int{"TF1 1080p50": 50, "TF1 50fps": 50, "TF1 1080p50fps": 50, "TF1 1080p": 0, "Canal 25": 0, "TF1 HD": 0, "Disney p30": 0} {
		if got := statedFrameRate(name); got != want {
			t.Errorf("%q states %d frames, want %d", name, got, want)
		}
	}
}
