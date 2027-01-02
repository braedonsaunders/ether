package plugins

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/plugins/wasm"
)

// An instance that takes the place of a large one is told what the owner saved, not
// what was saved when the server started, and signs in over the plugin's own route.
func TestReplacedInstanceHasTheSavedSettings(t *testing.T) {
	if os.Getenv("ETHER_TEST_POSTGRES") != "" {
		t.Skip("synctest bubbles cannot own PostgreSQL connections; replacing an instance is store-independent")
	}
	synctest.Test(t, func(t *testing.T) {
		eng := wasm.NewEngine(slog.New(slog.NewTextHandler(io.Discard, nil)))
		defer func() { _ = eng.Close() }()
		env := newTestEnv(t)
		env.m.RegisterRuntime("hosted", HostedRuntimeFactory(eng))
		proxy := &url.URL{Scheme: "socks5h", Host: "proxy.example:1080"}
		policy := egress.Policy{Enabled: true, Indexers: true, Proxy: proxy}
		var mu sync.Mutex
		var logins []string
		env.m.client = &http.Client{Transport: dataRoundTripper(func(r *http.Request) (*http.Response, error) {
			if got, err := policy.ExplicitProxy(egress.CapPlugins, r); err != nil || got != proxy {
				t.Errorf("a login left over %v, %v, not over the owner's route", got, err)
			}
			mu.Lock()
			logins = append(logins, r.URL.Query().Get("token"))
			mu.Unlock()
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader([]byte("ok"))), Header: make(http.Header), Request: r}, nil
		})}
		var doc map[string]any
		if err := json.Unmarshal(helloManifest("1.0.0"), &doc); err != nil {
			t.Fatal(err)
		}
		block := doc["ether"].(map[string]any)
		block["kind"], block["capabilities"] = "source", []string{"stream_source"}
		block["permissions"] = map[string]any{"secrets": []string{"api_token"}, "network": []string{"upstream.example.test"}}
		block["contributes"] = map[string]any{"source": map[string]any{"class": "indexer", "search": map[string]any{"categories": []int{3000}}}}
		manifest, _ := json.Marshal(doc)
		files := helloFiles()
		files["dist/plugin.js"] = []byte(`
let token = "none";
globalThis.handle = function(req) {
  if (req.path === "/ether/configure") {
    token = (req.body || {}).api_token || "none";
    ether.http.fetch({ url: "https://upstream.example.test/login?token=" + token });
    return { status: 200, body: {} };
  }
  if (req.path.endsWith("/big")) {
    const held = [];
    for (let i = 0; i < 160; i++) held.push("x".repeat(256 * 1024) + i);
  }
  return { status: 200, body: token };
};`)
		ctx := t.Context()
		prev, err := env.m.PreviewInstall(ctx, Source{Kind: "studio", Manifest: manifest, Files: files})
		if err != nil {
			t.Fatal(err)
		}
		rec, err := env.m.Install(ctx, prev, InstallOptions{AcceptAddedPermissions: true})
		if err != nil {
			t.Fatal(err)
		}
		ask := func(path string) string {
			t.Helper()
			resp, err := env.m.Call(ctx, rec.ID, Request{Method: "GET", Path: "/ether/v1/frontend/" + path})
			if err != nil {
				t.Fatal(err)
			}
			return strings.Trim(string(resp.Body), `"`)
		}
		for _, token := range []string{"first", "second"} {
			if fields, err := env.m.Configure(ctx, rec.ID, map[string]any{"api_token": token}); err != nil || len(fields) > 0 {
				t.Fatal(fields, err)
			}
		}
		if got := ask("big"); got != "second" {
			t.Fatalf("the plugin answers with %q", got)
		}
		mu.Lock()
		before := len(logins)
		mu.Unlock()
		time.Sleep(7 * time.Hour)
		synctest.Wait()
		mu.Lock()
		after := slices.Clone(logins[before:])
		mu.Unlock()
		if len(after) != 1 || after[0] != "second" {
			t.Fatalf("logins of the new instance = %q, want one with the saved token", after)
		}
		if got := ask("small"); got != "second" {
			t.Fatalf("the plugin answers with %q after its instance was replaced", got)
		}
		if err := env.m.SetEnabled(ctx, rec.ID, false); err != nil {
			t.Fatal(err)
		}
	})
}
