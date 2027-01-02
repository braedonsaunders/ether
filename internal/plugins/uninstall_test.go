package plugins

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/lifecycle"
)

// Removing a plugin answers once the plugin is purged. The clean-up goes on
// without the request, holds back a new install of the same plugin, and a
// clean-up cut short by the server's stop runs again at the next start.
func TestRemoveCleanUpOutlivesRequest(t *testing.T) {
	env := newTestEnv(t)
	server := &lifecycle.Group{}
	env.m.deps.Background = server
	ctx := context.Background()
	preview := func() *Preview {
		p, err := env.m.PreviewInstall(ctx, Source{Kind: "studio", Manifest: helloManifest("1.0.0"), Files: helloFiles()})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	rec, err := env.m.Install(ctx, preview(), InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}

	request, closePage := context.WithCancel(ctx)
	defer closePage()
	seen := make(chan error, 1)
	env.m.OnUninstall(func(hookCtx context.Context, _ string) {
		closePage()
		seen <- hookCtx.Err()
		if hookCtx.Err() == nil {
			<-hookCtx.Done() // still busy when the server stops
		}
	})
	req := httptest.NewRequestWithContext(request, http.MethodDelete, "/", nil)
	req.SetPathValue("id", rec.ID)
	res := httptest.NewRecorder()
	env.m.handleRemove(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("remove answered %d: %s", res.Code, res.Body)
	}
	if err := <-seen; err != nil {
		t.Fatalf("closing the page reached the clean-up: %v", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := env.m.lockForInstall(cancelled, rec.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("an install did not wait for the clean-up: %v", err)
	}
	server.Close()

	// The next start.
	env.m.deps.Background = &lifecycle.Group{}
	defer env.m.deps.Background.Close()
	var resumed []string
	env.m.uninstallHooks = nil
	env.m.OnUninstall(func(_ context.Context, id string) { resumed = append(resumed, id) })
	if err := env.m.ResumeUninstalls(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := env.m.Install(ctx, preview(), InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	if len(resumed) != 1 || resumed[0] != rec.ID {
		t.Fatalf("resumed clean-ups = %v", resumed)
	}
	if _, ok, err := env.m.store.kvGet(ctx, uninstallOwner, rec.ID); err != nil || ok {
		t.Fatalf("ended clean-up still recorded: %v %v", ok, err)
	}
}
