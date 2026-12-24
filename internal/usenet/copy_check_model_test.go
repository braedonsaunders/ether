package usenet

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// What a provider does with one article.
const (
	modelHas    = iota
	modelLacks  // refuses STAT and BODY
	modelClaims // answers STAT, refuses BODY
	modelDenies // refuses STAT, serves BODY
	modelOnce   // refuses the first request, then has it
	modelKinds
)

var modelNames = [modelKinds]string{"has", "lacks", "claims", "denies", "once"}

// copyWorld is a small made-up world: what each provider does with each
// article, and what is true of it.
type copyWorld struct {
	articles  []string
	kind      [][]int // by provider and article
	backbone  []string
	backfill  []bool
	failsFrom []int // the provider's requests from this one on fail, 0: never
	says      []bool
	doubtful  []bool
	body      []bool
	every     bool
}

func newCopyWorld(rng *rand.Rand) copyWorld {
	w := copyWorld{every: rng.IntN(2) == 0}
	// The articles that matter lie among others that are everywhere, over
	// two windows.
	odd := map[int]bool{}
	for range 1 + rng.IntN(6) {
		odd[rng.IntN(copyCheckWindow+16)] = true
	}
	n := copyCheckWindow + 16
	if rng.IntN(3) == 0 { // all of them in one window
		n = len(odd)
	}
	everyBody := rng.IntN(4) == 0
	for i := range n {
		w.articles = append(w.articles, fmt.Sprintf("a%d@x", i))
		w.doubtful = append(w.doubtful, rng.IntN(6) == 0)
		w.body = append(w.body, everyBody || rng.IntN(30) == 0)
	}
	providers := 1 + rng.IntN(3)
	shared := rng.IntN(2) == 0
	plain := rng.IntN(4) == 0 // only "has" and "lacks", nobody fails
	for p := range providers {
		kinds := make([]int, n)
		for i := range kinds {
			switch {
			case n < copyCheckWindow || odd[i]:
				if kinds[i] = rng.IntN(modelKinds); plain {
					kinds[i] %= 2
				}
			case p > 0:
				kinds[i] = rng.IntN(20) / 19 // now and then only the first has it
			}
		}
		backbone := fmt.Sprint("b", p)
		if shared && p > 0 {
			// Two accounts on one backbone mostly have the same articles.
			own := kinds
			backbone, kinds = "b0", slices.Clone(w.kind[0])
			for i := range kinds {
				if !plain && rng.IntN(5) == 0 {
					kinds[i] = own[i]
				}
			}
			shared = false
		}
		fails := 0
		if !plain && rng.IntN(4) == 0 {
			fails = 1 + rng.IntN(n+8)
		}
		w.kind, w.backbone = append(w.kind, kinds), append(w.backbone, backbone)
		w.failsFrom, w.says = append(w.failsFrom, fails), append(w.says, rng.IntN(2) == 0)
		w.backfill = append(w.backfill, p > 0 && rng.IntN(4) == 0)
	}
	return w
}

func (w copyWorld) any(i int, kinds ...int) bool {
	return slices.ContainsFunc(w.kind, func(k []int) bool { return slices.Contains(kinds, k[i]) })
}

// readable: some provider serves the article.
func (w copyWorld) readable(i int) bool { return w.any(i, modelHas, modelDenies, modelOnce) }

// inferred: some provider serves article i, but each that does shares its
// backbone with one that refuses the body, whose "no" speaks for it here.
func (w copyWorld) inferred(i int) bool {
	return !w.every && !slices.ContainsFunc(w.kind, func(k []int) bool {
		return k[i] != modelLacks && k[i] != modelClaims && !w.siblingRefuses(k, i)
	})
}

func (w copyWorld) siblingRefuses(kinds []int, i int) bool {
	at := slices.IndexFunc(w.kind, func(k []int) bool { return &k[0] == &kinds[0] })
	for p, k := range w.kind {
		if p != at && w.backbone[p] == w.backbone[at] && (k[i] == modelLacks || k[i] == modelClaims) {
			return true
		}
	}
	return false
}

func (w copyWorld) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "every=%v", w.every)
	for p := range w.kind {
		fmt.Fprintf(&b, "\n  provider %d on %s backfill=%v fails from request %d (says so %v)", p, w.backbone[p], w.backfill[p], w.failsFrom[p], w.says[p])
	}
	for i, id := range w.articles {
		var kinds []string
		for _, k := range w.kind {
			kinds = append(kinds, modelNames[k[i]])
		}
		if slices.ContainsFunc(kinds, func(k string) bool { return k != "has" }) || len(w.articles) < copyCheckWindow {
			fmt.Fprintf(&b, "\n  %s doubtful=%v body=%v: %s", id, w.doubtful[i], w.body[i], strings.Join(kinds, ", "))
		}
	}
	return b.String()
}

// check runs the copy check and reports which articles rest on a "yes" to
// STAT that no body bore out: each by a provider that was not asked for it.
func (w copyWorld) check(t *testing.T) (core.CopyResult, func(i int) bool) {
	t.Helper()
	type asked struct {
		p       int
		cmd, id string
	}
	var logMu sync.Mutex
	log := map[asked]bool{}
	var providers []config.UsenetProvider
	for p := range w.kind {
		s := nntptest.Start(t, nntptest.Options{})
		kind := map[string]int{}
		for i, id := range w.articles {
			kind[id] = w.kind[p][i]
			if kind[id] != modelLacks {
				addSeg(t, s, id, []byte("payload of "+id))
			}
		}
		var mu sync.Mutex
		requests, refused := 0, map[string]bool{}
		s.SetFault(func(cmd, id string) nntptest.Fault {
			if cmd != "STAT" && cmd != "BODY" {
				return nntptest.Fault{}
			}
			logMu.Lock()
			log[asked{p, cmd, id}] = true
			logMu.Unlock()
			mu.Lock()
			defer mu.Unlock()
			if requests++; w.failsFrom[p] > 0 && requests >= w.failsFrom[p] {
				if w.says[p] {
					return nntptest.Fault{Code: 502, Text: "download quota exceeded"}
				}
				return nntptest.Fault{Drop: true}
			}
			k := kind[id]
			if k == modelClaims && cmd == "BODY" || k == modelDenies && cmd == "STAT" || k == modelOnce && !refused[id] {
				refused[id] = true
				return nntptest.Fault{Code: 430, Text: "no such article"}
			}
			return nntptest.Fault{}
		})
		cfg := s.Provider(fmt.Sprint("p", p), 6)
		cfg.Priority, cfg.Backbone, cfg.Backfill = p, w.backbone[p], w.backfill[p]
		providers = append(providers, cfg)
	}
	f := newFetcher(t, providers, Options{})
	f.copyWait = noCopyWait
	check := core.CopyCheck{Articles: copyArticles(w.articles...), EveryProvider: w.every}
	for i := range check.Articles {
		check.Articles[i].Body, check.Articles[i].Doubtful = w.body[i], w.doubtful[i]
	}
	return f.CheckCopy(t.Context(), check), func(i int) bool {
		id := w.articles[i]
		return slices.ContainsFunc(w.kind, func(k []int) bool {
			p := slices.IndexFunc(w.kind, func(q []int) bool { return &q[0] == &k[0] })
			return k[i] == modelClaims && log[asked{p, "STAT", id}] && !log[asked{p, "BODY", id}]
		})
	}
}

// The verdict against the truth of many small worlds: ok only when every
// article can be read somewhere, missing only when a certain one can be read
// nowhere, else unclear. Two exceptions are counted: an article taken on a
// provider's word, which nobody read, and one that only an account serves
// whose backbone refused it, when the check lets that speak for the account.
func TestCopyCheckAgainstTheTruth(t *testing.T) {
	trusted, inferred := 0, 0
	verdicts := map[core.CopyVerdict]int{}
	for seed := range uint64(400) {
		w := newCopyWorld(rand.New(rand.NewPCG(seed, 7)))
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			got, unread := w.check(t)
			verdicts[got.Verdict]++
			wrong := func(why string) { t.Errorf("%v, article %d (%v): %s\n%v", got.Verdict, got.Missing, got.Why, why, w) }
			plain, sureGone, gone := !slices.ContainsFunc(w.failsFrom, func(n int) bool { return n > 0 }), false, false
			for i := range w.articles {
				plain = plain && !w.any(i, modelClaims) && (!w.readable(i) || !w.inferred(i))
				if w.readable(i) {
					continue
				}
				gone = true
				sureGone = sureGone || !w.doubtful[i]
				if got.Verdict != core.CopyOK {
					continue
				}
				if unread(i) && !w.body[i] {
					trusted++
				} else {
					wrong(w.articles[i] + " can be read nowhere")
				}
			}
			// there: the article a hole names is served after all.
			there := got.Missing >= 0 && w.readable(got.Missing)
			if there && w.inferred(got.Missing) {
				inferred++
				there = false
			}
			switch {
			case got.Verdict == core.CopyMissing && (got.Missing < 0 || there || w.doubtful[got.Missing]):
				wrong("that article is not certainly gone")
			case got.Verdict == core.CopyUnclear && got.Why == nil:
				wrong("no reason")
			case got.Verdict == core.CopyUnclear && got.Missing >= 0 && (there || !w.doubtful[got.Missing]):
				wrong("the article named is no doubtful hole")
			case plain && (got.Verdict == core.CopyMissing) != sureGone, plain && (got.Verdict == core.CopyOK) == gone:
				wrong("nothing keeps the check from the truth")
			}
		})
	}
	t.Logf("verdicts %v, %d articles taken on trust, %d on the word of a backbone", verdicts, trusted, inferred)
	if len(verdicts) != 3 {
		t.Errorf("verdicts %v: the worlds are too alike", verdicts)
	}
}
