package plugins

import (
	"slices"
	"testing"
)

func TestValidateSetupApps(t *testing.T) {
	const base = "ether.contributes.setup.steps[0].apps"
	for _, tc := range []struct {
		name    string
		apps    []SetupApp
		noKinds bool
		want    string
	}{
		{name: "Ether's app and an adapter", apps: []SetupApp{{App: "vela"}, {Adapter: "opds", Body: "Add this server.", Fields: []string{"name"}}}},
		{name: "unknown app", apps: []SetupApp{{App: "jellyfin"}}, want: base + "[0].app"},
		{name: "unknown adapter", apps: []SetupApp{{Adapter: "vela"}}, want: base + "[0].adapter"},
		{name: "neither", apps: []SetupApp{{Body: "Add this server."}}, want: base + "[0]"},
		{name: "both", apps: []SetupApp{{App: "vela", Adapter: "opds"}}, want: base + "[0]"},
		{name: "twice", apps: []SetupApp{{App: "vela"}, {App: "vela"}}, want: base + "[1]"},
		{name: "nothing to show", apps: []SetupApp{{App: "vela"}}, noKinds: true, want: base + "[0].app"},
		{name: "field of another step", apps: []SetupApp{{Adapter: "opds", Fields: []string{"other"}}}, want: base + "[0].fields[0]"},
		{name: "field of two apps", apps: []SetupApp{{App: "vela", Fields: []string{"name"}}, {Adapter: "opds", Fields: []string{"name"}}}, want: base + "[1].fields[0]"},
		{name: "two paragraphs", apps: []SetupApp{{App: "vela", Body: "One.\nTwo."}}, want: base + "[0].body"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := EtherBlock{Contributes: Contributes{
				MediaKinds:       []MediaKindMeta{{Key: "recording"}},
				FrontendAdapters: []FrontendAdapterMeta{{Key: "opds", Auth: "basic"}},
				Setup:            &SetupMeta{Steps: []SetupStep{{Key: "apps", Title: "Connect your apps", Fields: []string{"name"}, Apps: tc.apps}}},
			}}
			e.Settings = []byte(`{"fields":[{"key":"name"}]}`)
			if tc.noKinds {
				e.Contributes.MediaKinds = nil
			}
			var fields []string
			validateSetup(&e, func(field, _ string) { fields = append(fields, field) }, func(string, string, int) {})
			if tc.want == "" && len(fields) != 0 || tc.want != "" && !slices.Contains(fields, tc.want) {
				t.Fatalf("validation fields = %v, want %q", fields, tc.want)
			}
		})
	}
}
