package plugins

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestKeepPluginHealth(t *testing.T) {
	for _, mode := range []string{"crash", "retry", "timeout", "recovery"} {
		t.Run(mode, func(t *testing.T) {
			e := newTestEnv(t)
			now := time.Unix(1800000000, 0)
			e.m.now = func() time.Time { return now }
			rec := e.installHello(t, "1.0.0")
			ctx := core.WithKeptBackground(t.Context())
			if mode == "recovery" {
				e.m.recordFailure(t.Context(), rec.ID, "prior", false)
				now = now.Add(time.Hour)
			}
			before, _ := e.m.HealthOf(ctx, rec.ID)
			seen := false
			e.fake.routes["/stream/"] = func(Request) (Response, error) {
				seen = true
				switch mode {
				case "crash":
					return Response{}, errors.New("failure")
				case "retry":
					return Response{Status: 503}, nil
				case "timeout":
					return Response{}, context.DeadlineExceeded
				}
				return Response{Status: 200}, nil
			}
			_, err := e.m.Call(ctx, rec.ID, Request{Method: "GET", Path: "/stream/movie/tt123.json"})
			after, _ := e.m.HealthOf(ctx, rec.ID)
			if !seen || before.Status != after.Status || before.Restarts != after.Restarts || len(after.Failures) != len(before.Failures) || before.Slow != after.Slow || !after.NextRetry.Equal(before.NextRetry) {
				t.Fatalf("called=%v err=%v before=%+v after=%+v", seen, err, before, after)
			}
		})
	}
}
