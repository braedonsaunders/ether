package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestValidateSetupPlugin(t *testing.T) {
	const base = "ether.contributes.setup.steps[0].plugin"
	for _, tc := range []struct {
		name string
		step SetupStep
		want string
	}{
		{name: "valid", step: SetupStep{Optional: true, Plugin: &SetupPlugin{ID: "community.example.companion"}}},
		{name: "id", step: SetupStep{Plugin: &SetupPlugin{ID: "Companion"}}, want: base + ".id"},
		{name: "described", step: SetupStep{Plugin: &SetupPlugin{ID: "community.example.companion", Name: "The Companion", Summary: "Finds more places to look", Page: "https://example.com/companion"}}},
		{name: "long name", step: SetupStep{Plugin: &SetupPlugin{ID: "community.example.companion", Name: strings.Repeat("a", 61)}}, want: base + ".name"},
		{name: "plain http page", step: SetupStep{Plugin: &SetupPlugin{ID: "community.example.companion", Page: "http://example.com/companion"}}, want: base + ".page"},
		{name: "script page", step: SetupStep{Plugin: &SetupPlugin{ID: "community.example.companion", Page: "javascript:alert(1)"}}, want: base + ".page"},
		{name: "page with credentials", step: SetupStep{Plugin: &SetupPlugin{ID: "community.example.companion", Page: "https://a:b@example.com/"}}, want: base + ".page"},
		{name: "required", step: SetupStep{Required: true, Plugin: &SetupPlugin{ID: "community.example.companion"}}, want: base},
		{name: "test", step: SetupStep{Test: "/ether/v1/setup/connect/test", Plugin: &SetupPlugin{ID: "community.example.companion"}}, want: base},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.step.Key, tc.step.Title = "connect", "Add a plugin"
			e := EtherBlock{Contributes: Contributes{Setup: &SetupMeta{Steps: []SetupStep{tc.step}}}}
			var fields []string
			validateSetup(&e, func(field, _ string) { fields = append(fields, field) }, func(string, string, int) {})
			if tc.want == "" && len(fields) != 0 || tc.want != "" && !slices.Contains(fields, tc.want) {
				t.Fatalf("validation fields = %v, want %q", fields, tc.want)
			}
		})
	}
}

// The step follows the other plugin: skipped by the owner, installed, turned off.
func TestSetupPluginStepFollowsTheOtherPlugin(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	man := contentManifest()
	man.Ether.Contributes.Setup.Steps = append(man.Ether.Contributes.Setup.Steps, SetupStep{
		Key: "companion", Title: "Add a plugin", Optional: true,
		Plugin: &SetupPlugin{ID: "community.example.hello"},
	})
	install := func(raw []byte, files map[string][]byte) Record {
		t.Helper()
		p, err := env.m.PreviewInstall(ctx, Source{Kind: "studio", Manifest: raw, Files: files})
		if err != nil {
			t.Fatal(err)
		}
		rec, err := env.m.Install(ctx, p, InstallOptions{AcceptAddedPermissions: true})
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}
	raw, err := json.Marshal(man)
	if err != nil {
		t.Fatal(err)
	}
	rec := install(raw, map[string][]byte{"dist/plugin.js": []byte("// library")})
	status := func(want string) {
		t.Helper()
		state, err := env.m.SetupState(ctx, rec.ID)
		if err != nil || len(state) != 2 || state[1].Status != want {
			t.Fatalf("setup state = %+v, %v; want %s", state, err, want)
		}
	}
	status(SetupPending)
	if _, err := env.m.TestSetupStep(ctx, rec.ID, "companion"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("testing the step = %v; it must not pass without the plugin", err)
	}
	if err := env.m.SkipSetupStep(ctx, rec.ID, "companion"); err != nil {
		t.Fatal(err)
	}
	status(SetupSkipped)
	other := install(helloManifest("1.0.0"), helloFiles())
	status(SetupOK)
	if err := env.m.SetEnabled(ctx, other.ID, false); err != nil {
		t.Fatal(err)
	}
	status(SetupSkipped)
}
