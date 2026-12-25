package usenet

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// A server that says "later" is paused, and the error of the read it failed says until
// when, through every wrapping. Play asks once more then.
func TestPausedServerSaysUntilWhen(t *testing.T) {
	srv := nntptest.Start(t, nntptest.Options{})
	post, err := srv.Post(map[string][]byte{"film.mkv": make([]byte, 1000)}, 1000, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	srv.SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "BODY" {
			return nntptest.Fault{Code: 400, Text: "try again later"}
		}
		return nntptest.Fault{}
	})
	f := New([]config.UsenetProvider{srv.Provider("primary", 1)}, Options{MinIdle: -1, KeepAlive: -1})
	t.Cleanup(func() { _ = f.Close() })
	id := post.Files[0].Segments[0].MessageID
	_, _, err = f.BodyPart(context.Background(), id, nil, core.PriorityLive)
	if !errors.Is(err, ErrProviderBackoff) || !errors.Is(err, core.ErrSourceUnavailable) {
		t.Fatalf("a paused server answered %v", err)
	}
	if core.SourcePausedUntil(err).IsZero() || !core.SourceRetryAt(err).IsZero() {
		t.Fatalf("paused until %v, named by the server %v", core.SourcePausedUntil(err), core.SourceRetryAt(err))
	}
}
