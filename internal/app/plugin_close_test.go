package app

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/plugins"
)

// closingRuntime counts how often it is closed.
type closingRuntime struct{ closed atomic.Int32 }

func (*closingRuntime) Call(context.Context, plugins.Request) (plugins.Response, error) {
	return plugins.Response{Status: http.StatusOK, Body: json.RawMessage(`{"status":"ok"}`)}, nil
}

func (r *closingRuntime) Close() error { r.closed.Add(1); return nil }

// A closed server closes the runtimes its plugins ran in. One that stays open holds the
// whole server in memory for as long as the process lives.
func TestClosedServerClosesItsPlugins(t *testing.T) {
	a := setupTestAppIn(t, t.TempDir(), true, Options{}, nil)
	mgr, rt := a.pluginsRT.mgr, &closingRuntime{}
	mgr.RegisterRuntime("hosted", func(plugins.Installed) (plugins.Runtime, error) { return rt, nil })
	if err := installPerfMatrixSports(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Call(t.Context(), "community.example.matrixsports", plugins.Request{Method: http.MethodGet, Path: "/ether/health"}); err != nil {
		t.Fatal(err)
	}
	if n := rt.closed.Load(); n != 0 {
		t.Fatalf("the plugin's runtime was closed %d times while the server ran", n)
	}
	a.Close()
	if n := rt.closed.Load(); n != 1 {
		t.Fatalf("closing the server closed the plugin's runtime %d times, want once", n)
	}
}
