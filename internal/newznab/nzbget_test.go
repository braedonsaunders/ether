package newznab

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestNZBGetDelegatedGrabUsesVaultAndNeverFetchesDirect(t *testing.T) {
	dir := t.TempDir()
	var direct, submitted, removed atomic.Int32
	indexer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		direct.Add(1)
		_, _ = io.WriteString(w, fakeNZB)
	}))
	defer indexer.Close()
	rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var call struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(req.Body).Decode(&call); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		switch call.Method {
		case "append":
			submitted.Add(1)
			var name, target, category string
			var paused bool
			if len(call.Params) != 9 ||
				json.Unmarshal(call.Params[0], &name) != nil ||
				json.Unmarshal(call.Params[1], &target) != nil ||
				json.Unmarshal(call.Params[2], &category) != nil ||
				json.Unmarshal(call.Params[5], &paused) != nil || category != nzbGetCategory ||
				!paused || !strings.HasPrefix(target, indexer.URL+"/") || filepath.Base(name) != name {
				t.Error("wrong append request")
				w.WriteHeader(400)
				return
			}
			if strings.Contains(target, "id=failure") {
				_, _ = io.WriteString(w, `{"error":{"code":1}}`)
				return
			}
			if err := os.WriteFile(filepath.Join(dir, name), []byte(fakeNZB), 0600); err != nil {
				t.Error(err)
			}
			_, _ = io.WriteString(w, `{"result":42}`)
		case "editqueue":
			removed.Add(1)
			_, _ = io.WriteString(w, `{"result":true}`)
		default:
			t.Error("unexpected RPC method")
			w.WriteHeader(400)
		}
	}))
	defer rpc.Close()

	cfg := testConfig(indexer.URL + "/1/api")
	cfg.ID = "prowlarr-test-delegated"
	cfg.NZBGetHandoff = true
	n := &NZBGet{endpoint: rpc.URL, handoff: dir, client: rpc.Client()}
	c := New(cfg, nil, Options{NZBGet: n, Vault: &testVault{}})
	r := core.Release{ID: "one", GUID: "one", Name: "Fixture", NZBURL: indexer.URL + "/1/download?id=ok"}
	bg := core.WithUnattendedSearch(context.Background())
	if _, err := c.FetchNZB(bg, r); !errors.Is(err, core.ErrForegroundOnly) {
		t.Fatalf("background grab: %v", err)
	}
	for i := 0; i < 2; i++ {
		if got, err := c.FetchNZB(context.Background(), r); err != nil || string(got) != fakeNZB {
			t.Fatalf("delegated grab %d: %v", i, err)
		}
	}
	r.ID, r.GUID, r.NZBURL = "two", "two", indexer.URL+"/1/download?id=failure"
	if _, err := c.FetchNZB(context.Background(), r); err == nil {
		t.Fatal("expected RPC failure")
	}
	r.ID, r.GUID, r.NZBURL = "three", "three", rpc.URL+"/foreign"
	if _, err := c.FetchNZB(context.Background(), r); err == nil {
		t.Fatal("expected cross-origin refusal")
	}
	for _, link := range []string{"", indexer.URL + "/2/download?id=wrong", indexer.URL + "/1/api?t=search"} {
		r.ID, r.GUID, r.NZBURL = "reject"+link, "reject"+link, link
		if _, err := c.FetchNZB(context.Background(), r); err == nil {
			t.Fatal("unexpected delegated link accepted")
		}
	}
	if submitted.Load() != 2 || removed.Load() != 1 || direct.Load() != 0 {
		t.Fatalf("RPC submits=%d cleanups=%d direct grabs=%d", submitted.Load(), removed.Load(), direct.Load())
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatal("descriptor handoff was not cleaned up")
	}
}

func TestNZBGetOptIn(t *testing.T) {
	var direct atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { direct.Add(1); _, _ = io.WriteString(w, fakeNZB) }))
	defer server.Close()
	cfg := testConfig(server.URL + "/1")
	cfg.ID = "prowlarr-example"
	r := core.Release{ID: "test", Name: "Fixture", NZBURL: server.URL + "/1/download?id=ok"}
	c := New(cfg, nil, Options{NZBGet: &NZBGet{}, HTTPClient: server.Client()})
	if _, err := c.FetchNZB(context.Background(), r); err != nil || direct.Load() != 1 {
		t.Fatalf("default path: %v, direct=%d", err, direct.Load())
	}
	cfg.NZBGetHandoff = true
	c = New(cfg, nil, Options{HTTPClient: server.Client()})
	if _, err := c.FetchNZB(context.Background(), r); err == nil || direct.Load() != 1 {
		t.Fatal("missing RPC must fail closed")
	}
}
