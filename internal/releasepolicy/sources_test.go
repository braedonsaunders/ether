package releasepolicy

import (
	"encoding/json"
	"os"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// sourceCases is the console's table too: what it says beside the setting is what
// the server does.
const sourceCases = "../../web/src/test/fixtures/source-cases.json"

// Who may serve a profile and a version kept under it.
func TestSourcesChosen(t *testing.T) {
	raw, err := os.ReadFile(sourceCases)
	if err != nil {
		t.Fatal(err)
	}
	var table struct {
		Rows map[string]struct {
			ID, Kind         string
			OnlyChosen, NZBs bool
		}
		Cases []struct {
			Name   string
			Limits []*core.ReleaseSources
			Asked  []string
		}
	}
	if err := json.Unmarshal(raw, &table); err != nil || len(table.Cases) == 0 {
		t.Fatal(len(table.Cases), err)
	}
	for _, tc := range table.Cases {
		p := Sources(core.QualityProfile{Sources: tc.Limits[0]}, tc.Limits[1:]...)
		for name, row := range table.Rows {
			s := core.IndexerSource{ID: row.ID, Name: name, OnlyChosen: row.OnlyChosen, AddOn: row.Kind == "addon", NZBs: row.NZBs}
			if row.Kind != "usenet" {
				s.Protocol = core.ProtocolTorrent
			}
			if got, want := p.MayAsk(s), slices.Contains(tc.Asked, name); got != want {
				t.Errorf("%s: %s is asked: %v", tc.Name, name, got)
			}
		}
	}
}

// What the profile's rules leave out, and IPTV, which is neither debrid nor Usenet.
func TestSources(t *testing.T) {
	var (
		usenet  = core.IndexerSource{ID: "nzb", Name: "News Place"}
		torrent = core.IndexerSource{ID: "tor", Name: "Tracker", Protocol: core.ProtocolTorrent}
		special = core.IndexerSource{ID: "vip", Name: "Special", Protocol: core.ProtocolTorrent, OnlyChosen: true}
		addon   = core.IndexerSource{ID: "plugin:a", Name: "Links", Protocol: core.ProtocolTorrent, AddOn: true}
		nzbs    = core.IndexerSource{ID: "plugin:n", Name: "Posts", Protocol: core.ProtocolTorrent, AddOn: true, NZBs: true}
		iptv    = core.IndexerSource{ID: core.XtreamVODIndexerID, Name: core.XtreamVODIndexerID, Protocol: core.ProtocolHTTP}
	)
	all := map[string]core.IndexerSource{"usenet": usenet, "torrent": torrent, "special": special, "addon": addon, "nzbs": nzbs, "iptv": iptv}
	from := func(from string, ids ...string) *core.ReleaseSources {
		return &core.ReleaseSources{From: from, Indexers: ids}
	}
	rule := func(action, field, value string) core.ReleaseRule {
		return core.ReleaseRule{ID: action + field + value, Name: "rule", Action: action, Conditions: []core.ReleaseCondition{{Field: field, Operator: "equals", Value: value}}}
	}
	with := func(r core.ReleaseRule, change func(*core.ReleaseRule)) core.ReleaseRule { change(&r); return r }
	const everybody = "usenet torrent addon nzbs iptv"
	for _, tc := range []struct {
		name    string
		profile *core.ReleaseSources
		rules   []core.ReleaseRule
		asked   string
		key     bool // the answer is kept apart although everybody is asked
	}{
		{name: "nothing chosen", asked: everybody},
		{name: "an empty choice", profile: from(""), asked: everybody},
		{name: "debrid only", profile: from(core.SourcesDebrid), asked: "torrent addon nzbs"},
		{name: "a rule requires Usenet", rules: []core.ReleaseRule{rule("require", "protocol", "usenet")}, asked: "usenet addon nzbs"},
		{name: "a rule avoids Usenet", rules: []core.ReleaseRule{rule("avoid", "protocol", "usenet")}, asked: "torrent addon nzbs iptv"},
		{name: "a rule avoids an indexer by its name now, in any case", rules: []core.ReleaseRule{rule("avoid", "indexer", "TRACKER")}, asked: "usenet addon nzbs iptv"},
		{name: "a rule names an indexer by its id", rules: []core.ReleaseRule{rule("avoid", "indexer", "tor")}, asked: everybody, key: true},
		{name: "a rule requires one of two", rules: []core.ReleaseRule{with(rule("require", "indexer", "Tracker"), func(r *core.ReleaseRule) {
			r.Match = "any"
			r.Conditions = append(r.Conditions, core.ReleaseCondition{Field: "indexer", Operator: "contains", Value: "news"})
		})}, asked: "usenet torrent"},
		{name: "a rule prefers", rules: []core.ReleaseRule{rule("prefer", "protocol", "usenet")}, asked: everybody},
		{name: "a rule that is off", rules: []core.ReleaseRule{with(rule("require", "protocol", "usenet"), func(r *core.ReleaseRule) { r.Disabled = true })}, asked: everybody},
		{name: "a rule with an exception", rules: []core.ReleaseRule{with(rule("require", "protocol", "usenet"), func(r *core.ReleaseRule) {
			r.Unless = []core.ReleaseCondition{{Field: "name", Operator: "contains", Value: "remux"}}
		})}, asked: everybody},
		{name: "a rule with a fallback", rules: []core.ReleaseRule{with(rule("require", "protocol", "usenet"), func(r *core.ReleaseRule) {
			r.Fallback = []core.ReleaseCondition{{Field: "name", Operator: "contains", Value: "remux"}}
		})}, asked: everybody},
		{name: "a rule about the release too", rules: []core.ReleaseRule{with(rule("avoid", "protocol", "usenet"), func(r *core.ReleaseRule) {
			r.Conditions = append(r.Conditions, core.ReleaseCondition{Field: "name", Operator: "contains", Value: "remux"})
		})}, asked: everybody},
		{name: "a rule does not open the special one", profile: from(""), rules: []core.ReleaseRule{rule("require", "indexer", "Special")}, asked: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := Sources(core.QualityProfile{Sources: tc.profile, ReleaseRules: tc.rules})
			got := ""
			for _, name := range []string{"usenet", "torrent", "special", "addon", "nzbs", "iptv"} {
				if p.MayAsk(all[name]) {
					got += " " + name
				}
			}
			if got != "" {
				got = got[1:]
			}
			if got != tc.asked {
				t.Errorf("asked %q, want %q", got, tc.asked)
			}
			if tc.asked == everybody && (p.Key() != "") != tc.key {
				t.Errorf("nothing is left out, but the policy is %q", p.Key())
			}
		})
	}
}

// A named add-on's torrents do not serve where only Usenet may.
func TestSourcesNamedAddonRows(t *testing.T) {
	p := Sources(core.QualityProfile{Sources: &core.ReleaseSources{From: core.SourcesUsenet, Indexers: []string{"plugin:a"}}})
	rows := []core.Release{{ID: "t", Protocol: core.ProtocolTorrent}, {ID: "n"}, {ID: "h", Protocol: core.ProtocolHTTP}}
	if got := p.Take(core.IndexerSource{ID: "plugin:a", AddOn: true, OnlyChosen: true}, rows); len(got) != 1 || got[0].ID != "n" || len(rows) != 3 || rows[0].ID != "t" {
		t.Fatalf("left %v of %v", got, rows)
	}
}

func TestSourcesCover(t *testing.T) {
	of := func(from string, ids ...string) *core.SourcePolicy {
		return Sources(core.QualityProfile{Sources: &core.ReleaseSources{From: from, Indexers: ids}})
	}
	debrid, usenet, named, both := of(core.SourcesDebrid), of(core.SourcesUsenet), of("", "vip"), core.OneOfSourcePolicies(of(core.SourcesDebrid), of(core.SourcesUsenet))
	for _, tc := range []struct {
		name string
		p, q *core.SourcePolicy
		want bool
	}{
		{"the same", debrid, of(core.SourcesDebrid), true},
		{"everything for debrid", nil, debrid, true},
		{"debrid for everything", debrid, nil, false},
		{"debrid for Usenet", debrid, usenet, false},
		{"everything for a named indexer, which may be special", nil, named, false},
		{"either for one", both, usenet, true},
		{"one for either", usenet, both, false},
		{"everything for either", nil, both, true},
		{"named and everything for both", core.OneOfSourcePolicies(nil, named), named, true},
	} {
		if got := tc.p.Covers(tc.q); got != tc.want {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
	if core.OneOfSourcePolicies(nil, debrid) != nil {
		t.Error("everything and debrid is not everything")
	}
}
