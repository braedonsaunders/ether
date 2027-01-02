package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins/wasm"
)

const releasePending = `{"pending":true,"retryInMs":3000,"job":"/ether/job/make"}`

// preparationEnv installs a plugin whose /ether/job/make reports the release it
// was started for and then waits for one value on finish.
func preparationEnv(t *testing.T) (env *testEnv, id string, started chan string, finish chan struct{}) {
	t.Helper()
	env = newTestEnv(t)
	id = env.installHello(t, "1.0.0").ID
	started, finish = make(chan string, 64), make(chan struct{})
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	env.fake.routes["/ether/job/make"] = func(req Request) (Response, error) {
		var body struct {
			Release string `json:"release"`
		}
		_ = json.Unmarshal(req.Body, &body)
		started <- body.Release
		select {
		case <-finish:
		case <-stop:
		}
		return Response{Status: 200, Body: json.RawMessage(`{"done":true}`)}, nil
	}
	return env, id, started, finish
}

func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(time.Minute):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

func releaseJobs(m *Manager, pluginID string) (states []string) {
	m.jobs.Range(func(k, v any) bool {
		if strings.HasPrefix(k.(string), pluginID+"|resolver|release|") {
			states = append(states, v.(*actionJob).snapshot().State)
		}
		return true
	})
	return states
}

// Only a job that was accepted is reported as preparing. A full pool is
// jobs_busy, and a job name Ether cannot run makes the release unavailable.
func TestReleasePreparationTellsBusyFromStarted(t *testing.T) {
	env, id, started, finish := preparationEnv(t)
	ask := func(release, reply string) error {
		return env.m.StartReleasePreparation(id, release, json.RawMessage(reply))
	}

	for _, reply := range []string{`{"files":[{"path":"a.bin"}]}`, `{"pending":false,"job":"/ether/job/make"}`, `[]`, ``} {
		if err := ask("ready", reply); err != nil {
			t.Errorf("%s: %v", reply, err)
		}
	}
	for _, reply := range []string{
		`{"pending":true,"job":"make"}`, `{"pending":true,"job":"/ether/view/home"}`, `{"pending":true,"job":"/ether/job/../view/home"}`,
		`{"pending":true,"job":"/ether/job/make?x=1"}`, `{"pending":true,"job":"/ether/job/` + strings.Repeat("m", 256) + `"}`,
		`{"pending":true,"job":7}`, `{"pending":true,"retryInMs":"soon"}`,
	} {
		if err := ask("bad", reply); !errors.Is(err, core.ErrSourceUnavailable) || errors.Is(err, core.ErrPreparing) {
			t.Errorf("%.80s: %v, want the release to be unavailable", reply, err)
		}
	}
	if err := ask("elsewhere", `{"pending":true}`); !errors.Is(err, core.ErrPreparing) {
		t.Errorf("pending without a job: %v", err)
	}
	if jobs := releaseJobs(env.m, id); len(jobs) != 0 {
		t.Fatalf("jobs before one was named: %v", jobs)
	}

	for i := range ResolverJobConcurrency {
		if err := ask(fmt.Sprint("r", i), releasePending); !errors.Is(err, core.ErrPreparing) {
			t.Fatalf("release %d: %v", i, err)
		}
	}
	for range ResolverJobConcurrency {
		receive(t, started, "a job to start")
	}
	busy := ask("late", releasePending)
	if !errors.Is(busy, core.ErrJobsBusy) || errors.Is(busy, core.ErrPreparing) {
		t.Fatalf("fifth release: %v, want jobs busy", busy)
	}
	var fault *wasm.Fault
	if err := mapHostError(busy); !errors.As(err, &fault) || fault.Code != "jobs_busy" || fault.RetryAfterSec != 3 {
		t.Fatalf("fault for the calling plugin = %+v", fault)
	}
	if err := ask("r0", releasePending); !errors.Is(err, core.ErrPreparing) {
		t.Fatalf("a running release while the pool is full: %v", err)
	}

	finish <- struct{}{}
	deadline := time.Now().Add(time.Minute)
	for err := busy; !errors.Is(err, core.ErrPreparing); err = ask("late", releasePending) {
		if !errors.Is(err, core.ErrJobsBusy) || time.Now().After(deadline) {
			t.Fatalf("after a job finished: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
	if got := receive(t, started, "the late job"); got != "late" {
		t.Fatalf("started %q, want late", got)
	}
}

// The calling plugin reads jobs_busy from sources.resolve, which hides every
// backend error it does not know.
func TestReleaseFilesTellTheCallerJobsAreBusy(t *testing.T) {
	env, id, started, _ := preparationEnv(t)
	caller := installContent(t, env)
	env.m.SetKindBackends(KindBackends{
		ResolveSourcesResult: func(_ context.Context, _ string, q core.SourceQuery) (core.SourceResolveResult, error) {
			err := env.m.StartReleasePreparation(id, q.Candidate.PluginRelease.ID, json.RawMessage(releasePending))
			return core.SourceResolveResult{Started: errors.Is(err, core.ErrPreparing)}, err
		},
	})
	for i := range ResolverJobConcurrency {
		if err := env.m.StartReleasePreparation(id, fmt.Sprint("r", i), json.RawMessage(releasePending)); !errors.Is(err, core.ErrPreparing) {
			t.Fatalf("release %d: %v", i, err)
		}
		receive(t, started, "a job to start")
	}

	bridge := hostBridge{h: env.m.HostFor(caller.ID)}
	query := fmt.Sprintf(`[{"kind":"release_files","candidate":{"title":"Late","pluginRelease":{"plugin":%q,"id":"late"}}}]`, id)
	_, err := bridge.CallHost(t.Context(), "sources.resolve", json.RawMessage(query))
	var fault *wasm.Fault
	if !errors.As(err, &fault) || fault.Code != "jobs_busy" || fault.RetryAfterSec != 3 || fault.Message == "" {
		t.Fatalf("release_files with every job running = %+v (%v), want jobs_busy after 3 s", fault, err)
	}
}

func TestReleasePreparationManyAsksRunOneJob(t *testing.T) {
	env, id, started, _ := preparationEnv(t)
	const asks = 200
	errs := make(chan error, asks)
	var wg sync.WaitGroup
	for range asks {
		wg.Go(func() { errs <- env.m.StartReleasePreparation(id, "r1", json.RawMessage(releasePending)) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if !errors.Is(err, core.ErrPreparing) {
			t.Fatalf("ask: %v", err)
		}
	}
	if got := receive(t, started, "the job"); got != "r1" {
		t.Fatalf("job payload release = %q", got)
	}
	if jobs := releaseJobs(env.m, id); len(jobs) != 1 || jobs[0] != "running" || len(started) != 0 {
		t.Fatalf("jobs = %v and %d more started, want one running", jobs, len(started))
	}
}

// A job that runs past the plugin's time limit ends as an error and gives its
// place back: the next ask starts it again.
func TestReleasePreparationStartsAgainAfterItsJobExpired(t *testing.T) {
	env, id, started, _ := preparationEnv(t)
	env.m.deps.ReadRuntimeConfig = func() config.Plugins {
		return config.Plugins{RuntimeOverrides: map[string]config.PluginRuntimeLimits{id: {Deadline: "20ms"}}}
	}
	env.fake.routes["/ether/job/make"] = func(Request) (Response, error) {
		started <- "again"
		return Response{Status: 200, Body: json.RawMessage(`{"continueInMs":60000}`)}, nil
	}
	ask := func() error { return env.m.StartReleasePreparation(id, "r1", json.RawMessage(releasePending)) }
	for run := range 2 {
		if err := ask(); !errors.Is(err, core.ErrPreparing) {
			t.Fatalf("run %d: %v", run, err)
		}
		var job *actionJob
		env.m.jobs.Range(func(k, v any) bool {
			if strings.HasPrefix(k.(string), id+"|resolver|release|") {
				job = v.(*actionJob)
			}
			return true
		})
		receive(t, job.done, "the job to expire")
		if s := job.snapshot(); s.State != "error" || !strings.Contains(s.Error, "total time limit") && !strings.Contains(s.Error, context.DeadlineExceeded.Error()) {
			t.Fatalf("run %d ended as %q: %s", run, s.State, s.Error)
		}
	}
}
