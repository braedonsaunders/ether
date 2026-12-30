package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/plugins"
)

// A step that names another plugin says why the Marketplace can't offer it, until that plugin is
// installed from anywhere.
func TestSetupStepSaysWhetherThePluginItNamesCanBeOffered(t *testing.T) {
	a := setupTestAppConfigured(t, true, Options{}, func(c *config.Config) {
		c.Plugins.Marketplaces = []config.Marketplace{}
	})
	install := func(id, setup string) {
		t.Helper()
		raw := fmt.Sprintf(`{"id":%q,"name":"Plugin","version":"1.0.0","description":"A plugin","ether":{"protocol":1,"kind":"extension","summary":"A plugin","runtime":{"kind":"hosted","entry":"dist/plugin.js"},"contributes":{%s}}}`, id, setup)
		p, err := a.pluginsRT.mgr.PreviewInstall(t.Context(), plugins.Source{
			Kind: "studio", Manifest: json.RawMessage(raw), Files: map[string][]byte{"dist/plugin.js": []byte("function handle() { return { status: 200, body: { status: \"ok\" } }; }")},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.pluginsRT.mgr.Install(t.Context(), p, plugins.InstallOptions{AcceptAddedPermissions: true}); err != nil {
			t.Fatal(err)
		}
	}
	install("community.example.main", `"setup":{"steps":[{"key":"companion","title":"Add the companion","optional":true,"plugin":{"id":"community.example.companion"}}]}`)
	step := func() setupStepDTO {
		t.Helper()
		w := httptest.NewRecorder()
		(&librariesConsole{app: a}).setupHandler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/community.example.main", nil))
		var got struct{ Steps []setupStepDTO }
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK || len(got.Steps) != 1 {
			t.Fatalf("setup = %d %s", w.Code, w.Body)
		}
		return got.Steps[0]
	}
	if got := step(); got.Status != plugins.SetupPending || got.PluginName != "" || got.PluginOffer == nil || got.PluginOffer.Unavailable != "off" {
		t.Fatalf("before = %+v, offer %+v", got, got.PluginOffer)
	}
	install("community.example.companion", "")
	if got := step(); got.Status != plugins.SetupOK || got.PluginName != "Plugin" || got.PluginOffer != nil {
		t.Fatalf("after = %+v, offer %+v", got, got.PluginOffer)
	}
}
