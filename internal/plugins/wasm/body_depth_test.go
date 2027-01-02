package wasm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestDeeplyNestedBodyNeverReachesTheGuest(t *testing.T) {
	var logs lockedBuffer
	eng := NewEngine(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelError})))
	defer eng.Close()
	host := HostFunc(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`null`), nil
	})
	p, err := eng.LoadJS("demo", "1.0.0", `function handle(req) {
		if (req.path === "/crash") JSON.parse("[".repeat(9000) + "]".repeat(9000));
		return { status: 200, body: { seen: req.body !== undefined } };
	}`, host, Limits{PoolSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	nested := func(n int) json.RawMessage {
		return json.RawMessage(strings.Repeat("[", n) + strings.Repeat("]", n))
	}
	call := func(body json.RawMessage) error {
		_, out, err := p.CallDetailed(t.Context(), Request{Method: "POST", Path: "/frontend/demo/x", Body: body})
		if out.Trap {
			t.Fatalf("the guest trapped: %v", err)
		}
		return err
	}

	// Brackets inside text are not nesting.
	text, _ := json.Marshal(map[string]string{"name": `\"` + strings.Repeat("[{", 2000)})
	for _, body := range []json.RawMessage{nested(maxBodyDepth), text} {
		if err := call(body); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []int{maxBodyDepth + 1, 6000} {
		if err := call(nested(n)); !errors.Is(err, ErrRequestTooDeep) || !errors.Is(err, ErrRequestEncode) {
			t.Fatalf("depth %d: %v", n, err)
		}
	}
	// Past Go's own depth limit a body arrives as bytes only.
	raw := func(s string) error {
		_, _, err := p.CallDetailed(t.Context(), Request{Method: "POST", Path: "/frontend/demo/x", BodyBase64: base64.StdEncoding.EncodeToString([]byte(s))})
		return err
	}
	if err := raw(string(nested(10001))); !errors.Is(err, ErrRequestTooDeep) {
		t.Fatalf("bytes only: %v", err)
	}
	// Bytes that are no JSON are not judged by their brackets.
	if err := raw("x" + strings.Repeat("[", 2000)); err != nil {
		t.Fatal(err)
	}
	if logs.String() != "" {
		t.Fatalf("a refused body is not an error of the plugin: %s", logs.String())
	}

	// A guest that crashes on its own says so, once.
	if _, out, err := p.CallDetailed(t.Context(), Request{Method: "GET", Path: "/crash"}); err == nil || !out.Trap {
		t.Fatalf("expected a trap: %v", err)
	}
	if n := strings.Count(logs.String(), "plugin instance crashed"); n != 1 {
		t.Fatalf("crash logged %d times: %s", n, logs.String())
	}
}
