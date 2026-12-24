package debrid

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// TestKeepExactAnswer: a bad answer about one item, whatever is wrong with it,
// is about that item. Only a refusal by the account ends the reading, for
// failures and for misses alike.
func TestKeepExactAnswer(t *testing.T) {
	item := func(id string) string {
		return `{"success":true,"data":{"id":` + id + `,"hash":"` + testHash + `","download_state":"cached","download_present":true,"download_finished":true,"files":[{"id":1,"name":"movie","size":1024}]}}`
	}
	for _, tc := range []struct {
		name    string
		status  int // 0: no answer
		body    string
		refused bool
	}{
		{"another id", 200, item("8"), false},
		{"null", 200, `{"success":true,"data":null}`, false},
		{"unreadable", 200, `<html>`, false},
		{"in part", 206, item("7"), false},
		{"server error", 500, `{"success":false,"error":"DATABASE_ERROR","data":null}`, false},
		{"unavailable", 503, `{}`, false},
		{"no answer", 0, "", false},
		{"bad key", 401, `{"success":false,"error":"BAD_TOKEN","data":null}`, true},
		{"plan", 403, `{"success":false,"error":"PLAN_RESTRICTED_FEATURE","data":null}`, true},
		{"rate limit", 429, `{}`, true},
	} {
		for _, missing := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/missing=%v", tc.name, missing), func(t *testing.T) {
				s, _ := obsService(t, []string{config.DebridTorBox}, func(_ string, r *http.Request) (int, string) {
					switch {
					case r.URL.Path != tbListPath:
						return 200, ""
					case r.URL.Query().Get("id") != "":
						return tc.status, tc.body
					}
					return 200, tbList(tbRow("7", testHash, "cached"))
				})
				o := s.ObserveKeepAccount(context.Background(), "id-torbox", obsClock)
				if !o.Whole() || o.MissingLookup() == nil {
					t.Fatalf("%+v", o)
				}
				var err error
				if missing {
					err = o.MissingLookup()(t.Context(), "7").Err
				} else {
					_, err = o.CopyFacts()(t.Context(), testHash, "7", []KeepFile{{Path: "movie", Size: 1024}})
				}
				if err == nil {
					t.Fatal("no error")
				}
				if o.Answered() == tc.refused || (o.MissingLookup() == nil) != tc.refused || (o.CopyFacts() == nil) != tc.refused || KeepUnasked(err) != tc.refused {
					t.Errorf("answered %v, unasked %v after %v", o.Answered(), KeepUnasked(err), err)
				}
			})
		}
	}
}

// TestKeepExactErrors: what each error of an exact question does. A refusal by
// the service ends the questions and the reading counts for nothing. What
// Ether holds back itself only ends the questions. Any other error is about
// the one item.
func TestKeepExactErrors(t *testing.T) {
	const item, held, refused = "about the item", "held back", "refused"
	at := time.Now().Add(time.Minute)
	throttled := &core.DebridThrottleError{Provider: "x", Until: at}
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"key", fmt.Errorf("401: %w", ErrAuth), refused},
		{"paused for the key", keepUnsent{fmt.Errorf("paused: %w", ErrAuth)}, refused},
		{"rate limit", ErrRateLimited, refused},
		{"rate limit with a time", fmt.Errorf("%w: %w", throttled, ErrRateLimited), refused},
		{"the pause after it", keepUnsent{throttled}, refused},
		{"the pause after it, at the pacer", fmt.Errorf("%w: %w", throttled, core.ErrBudgetExhausted), refused},
		{"another time to wait from the service", &core.SourceCooldownError{Account: "x", Until: at, Cause: ErrTransport}, refused},
		{"no slot", keepUnsent{errBackgroundUndecided}, held},
		{"no slot, for a job", keepUnsent{core.ErrWaitingForSlot}, held},
		{"Play goes first", keepUnsent{ErrListIncomplete}, held},
		{"budget used up", core.ErrBudgetExhausted, held},
		{"budget used up, with a time", &core.SourceCooldownError{Account: "x", Until: at, Cause: core.ErrWaitingForSlot}, held},
		{"background work not allowed", errBackgroundUndecided, held},
		{"paused after failures", keepUnsent{errors.New("paused")}, held},
		{"account replaced", errKeepLookupAccount, held},
		{"no time left before it could leave", keepUnsent{context.DeadlineExceeded}, held},
		{"no answer in time", fmt.Errorf("%w: %w", ErrTransport, context.DeadlineExceeded), item},
		{"no answer", ErrTransport, item},
		{"in part", ErrListIncomplete, item},
		{"no id", errKeepLookupAnswer, item},
		{"gone", ErrGone, item},
		{"none", nil, item},
	} {
		got := item
		if exactRefused(tc.err) {
			got = refused
		} else if KeepUnasked(tc.err) {
			got = held
		}
		if got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}
