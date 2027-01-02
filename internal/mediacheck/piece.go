// Package mediacheck keeps one complete set of answers on a running play.
package mediacheck

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"runtime/debug"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

type Keeper struct {
	Down, Alone func() bool
	Now         func() time.Time
	Window      time.Duration
	// Patience is how long a request that has a kept yes waits for new answers,
	// all of them together. Without one it waits as long as for the others.
	Patience time.Duration
	// Reach asks the database for a sign of life.
	Reach func(context.Context) error
}
type Play struct {
	mu   sync.Mutex
	last answers
	// late are the yeses to questions that went on without their request, for
	// the next one. A slow database is asked one question a piece that way.
	late answers
	out  int // such questions that are still not answered
}
type answers struct {
	key    [32]byte
	epoch  uint64
	at     time.Time
	values map[any]any
}
type piece struct {
	*Keeper
	mu                                sync.Mutex
	play                              *Play
	old, next, late                   answers
	began                             func() time.Time // when the first question was asked
	remote, borrowed, missing, denied bool
	beat                              bool // a heartbeat: nobody waits for it
}
type answer[T any] struct {
	value T
	err   error
}
type mark struct{}

func current(ctx context.Context) *piece { p, _ := ctx.Value(mark{}).(*piece); return p }
func Silent(ctx context.Context) bool {
	p := current(ctx)
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.borrowed || p.Down()
}
func Remote(ctx context.Context, fallback bool) bool {
	if p := current(ctx); Silent(ctx) {
		return p.remote
	}
	return fallback
}
func Marked(ctx context.Context) bool { return current(ctx) != nil }

// Kept is the play that this request's answers are kept with, or nil.
func Kept(ctx context.Context) *Play {
	if p := current(ctx); p != nil {
		return p.play
	}
	return nil
}
func (s *Play) Forget() {
	if s != nil {
		s.mu.Lock()
		s.last = answers{epoch: s.last.epoch + 1}
		s.mu.Unlock()
	}
}

// Kept reports that a request was answered with a yes that the next ones can go on with.
func (s *Play) Kept() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last.values != nil
}

func (p *piece) usable() bool {
	return p.old.values != nil && p.old.key == p.next.key && (p.Now().Sub(p.old.at) < p.Window || p.Down() && p.Alone())
}

func Ask[T any](ctx context.Context, question any, read func(context.Context) (T, error)) (T, error) {
	p := current(ctx)
	if p == nil {
		return read(ctx)
	}
	var v T
	err := sql.ErrConnDone
	kept, ok := p.old.values[question].(answer[T])
	if late, ok := p.late.values[question].(answer[T]); ok && !p.Down() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.next.values[question] = late
		return late.value, ctx.Err()
	}
	ask := func(ctx context.Context) (T, error) {
		v, err := read(ctx)
		// Many checks say no where they could not read. So a refusal that this
		// play has not kept yet counts only from a database that answers.
		if kept.err == nil && p.Reach != nil && err != nil && !store.IsTemporary(err) {
			if p.Reach(ctx) != nil {
				err = sql.ErrConnDone
			} else {
				v, err = read(ctx)
			}
		}
		if err != nil && ctx.Err() != nil {
			err = ctx.Err()
		}
		return v, err
	}
	switch {
	case p.Down():
	case !p.usable():
		v, err = ask(ctx)
	case ok && kept.err == nil && p.Patience > 0:
		v, err = askBriefly(ctx, p, question, ask)
	default:
		q, cancel := context.WithDeadline(ctx, p.began().Add(askFor))
		v, err = ask(q)
		cancel()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if ctx.Err() != nil {
		return v, ctx.Err()
	}
	if store.IsTemporary(err) {
		if ok && p.usable() {
			p.borrowed = true
			return kept.value, kept.err
		}
		p.missing = true
	} else {
		// A later surface can succeed after an earlier one refused.
		p.next.values[question] = answer[T]{v, err}
		p.denied = p.denied || err != nil
	}
	return v, err
}

// askFor bounds the questions of a request whose play has kept answers.
const askFor = 4 * time.Second

// askBriefly waits for an answer only while the picture can't notice. The
// question goes on without the request: giving one up costs PostgreSQL the
// connection. A yes that comes late is for the next request, and a no still ends
// the kept answers. While one is out, the pieces of a play ask nothing more.
func askBriefly[T any](ctx context.Context, p *piece, question any, ask func(context.Context) (T, error)) (T, error) {
	var none T
	wait, at := time.Until(p.began().Add(p.Patience)), p.Now()
	p.play.mu.Lock()
	out := p.play.out > 0 && !p.beat
	p.play.mu.Unlock()
	if wait <= 0 || out {
		return none, sql.ErrConnDone
	}
	q, cancel := context.WithDeadline(context.WithoutCancel(ctx), p.began().Add(askFor))
	done, left := make(chan answer[T]), make(chan struct{})
	defer close(left)
	go func() {
		defer cancel()
		a := answer[T]{err: sql.ErrConnDone}
		func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Error("a check of a running play failed", "err", r, "stack", string(debug.Stack()))
				}
			}()
			v, err := ask(q)
			a = answer[T]{v, err}
		}()
		select {
		case done <- a:
		case <-left:
			p.play.answered(p.next, question, a, a.err, at)
		}
	}()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case a := <-done:
		return a.value, a.err
	case <-timer.C:
	case <-ctx.Done():
	}
	p.play.mu.Lock()
	p.play.out++
	p.play.mu.Unlock()
	return none, sql.ErrConnDone
}

// answered takes the answer to a question that went on without its request.
func (s *Play) answered(asked answers, question, a any, err error, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.out--
	switch {
	case err != nil && !store.IsTemporary(err):
		s.last = answers{epoch: s.last.epoch + 1}
	case err == nil && s.last.epoch == asked.epoch:
		if s.late.epoch != asked.epoch || s.late.key != asked.key || s.late.values == nil {
			s.late = answers{key: asked.key, epoch: asked.epoch, at: at, values: map[any]any{}}
		}
		if at.Before(s.late.at) {
			s.late.at = at
		}
		s.late.values[question] = a
	}
}

func Check(ctx context.Context, question any, read func(context.Context) error) error {
	_, err := Ask(ctx, question, func(c context.Context) (bool, error) { return true, read(c) })
	return err
}

func (k *Keeper) begin(s *Play, key [32]byte, remote bool) *piece {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := &piece{
		Keeper: k, play: s, old: s.last, remote: remote,
		next:  answers{key: key, epoch: s.last.epoch, values: map[any]any{}},
		began: sync.OnceValue(time.Now),
	}
	if s.late.epoch == s.last.epoch && s.late.key == key && k.Now().Sub(s.late.at) < k.Window {
		p.late = answers{at: s.late.at, values: maps.Clone(s.late.values)}
	} else if s.late.values != nil && s.late.key == key {
		s.late = answers{}
	}
	return p
}

// Recheck gives a transfer heartbeat its own deadline. A heartbeat alone
// cannot publish a new set of answers for the next request.
func Recheck(ctx context.Context, check func(context.Context) error) error {
	p := current(ctx)
	q := p.begin(p.play, p.next.key, p.remote)
	q.beat, q.late = true, answers{}
	if q.old.epoch != p.next.epoch && Silent(ctx) {
		return sql.ErrConnDone
	}
	err := check(context.WithValue(ctx, mark{}, q))
	if err != nil && ctx.Err() == nil && q.denied && q.old.key == p.next.key {
		p.play.Forget()
	}
	return err
}

type response struct {
	http.ResponseWriter
	p             *piece
	ctx           context.Context
	sent, blocked bool
	head          bool // it asks less than the media, so it keeps no answers
}

func (w *response) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *response) Flush() {
	w.WriteHeader(200)
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}
func (w *response) ReadFrom(r io.Reader) (int64, error) {
	w.WriteHeader(http.StatusOK)
	if w.blocked {
		return 0, context.Canceled
	}
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		return rf.ReadFrom(r)
	}
	return io.Copy(w.ResponseWriter, r)
}
func (w *response) Write(b []byte) (int, error) {
	w.WriteHeader(200)
	if w.blocked {
		return 0, context.Canceled
	}
	return w.ResponseWriter.Write(b)
}
func (w *response) WriteHeader(status int) {
	if w.sent {
		return
	}
	w.sent = true
	p := w.p
	if w.ctx.Err() != nil {
		w.blocked = true
		return
	}
	p.mu.Lock()
	p.play.mu.Lock()
	a := p.play.last
	refused := status >= 400
	complete := !p.borrowed && !p.missing && len(p.next.values) > 0
	changed := a.epoch != p.next.epoch
	switch {
	case refused && p.denied:
		if a.key == p.next.key {
			p.play.last = answers{epoch: a.epoch + 1}
		}
	case refused && p.missing, p.borrowed && (changed || !p.usable()):
		w.blocked = true
		w.Header().Set("Retry-After", "2")
		status = http.StatusServiceUnavailable
	case status >= 200 && status < 300 && !changed && complete && !w.head:
		// Together they are as old as the oldest of them.
		if p.next.at = p.Now(); len(p.late.values) > 0 {
			p.next.at = p.late.at
		}
		p.play.late = answers{}
		p.play.last = p.next
		p.play.last.values = maps.Clone(p.next.values)
	}
	p.play.mu.Unlock()
	p.mu.Unlock()
	if w.blocked {
		w.Header().Del("Content-Length")
	}
	w.ResponseWriter.WriteHeader(status)
}

func (k Keeper) Serve(next http.Handler, w http.ResponseWriter, r *http.Request, s *Play, credential string, remote bool) bool {
	if s == nil || credential == "" || Marked(r.Context()) || r.Method != "GET" && r.Method != "HEAD" {
		return false
	}
	p := k.begin(s, sha256.Sum256([]byte(credential)), remote)
	if k.Down() && !p.usable() {
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(503)
		return true
	}
	next.ServeHTTP(&response{ResponseWriter: w, p: p, ctx: r.Context(), head: r.Method == http.MethodHead}, r.WithContext(context.WithValue(r.Context(), mark{}, p)))
	return true
}
