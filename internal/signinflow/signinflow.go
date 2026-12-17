// Package signinflow keeps pending browser redirect sign-ins for sign-in
// plugins. The plugin talks to its provider; this package only makes sure a
// flow is used once, by the browser that started it, within FlowTTL.
//
// A flow has three random values. The state travels through the provider
// and back to the callback. The binding stays in the starting browser (the
// caller keeps it in a host-only cookie), and both the callback and the
// redemption must present it, so a callback URL replayed in another browser
// is refused. The handle is handed to the starting page after the callback
// and is redeemed once.
package signinflow

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/plugins/signinwire"
)

// FlowTTL bounds how long a person has to finish signing in at the provider
// and for the starting page to redeem the result.
const FlowTTL = 10 * time.Minute

// maxFlows caps pending flows so unauthenticated starts cannot grow memory
// without bound. Starts are also rate limited by the caller.
const maxFlows = 1024

var (
	// ErrExpired means the handle or state is unknown, used or expired.
	ErrExpired = errors.New("signinflow: sign-in expired")
	// ErrBusy means too many sign-ins are pending.
	ErrBusy = errors.New("signinflow: too many pending sign-ins")
	// ErrRejected means the sign-in was refused or came from another browser.
	ErrRejected = errors.New("signinflow: sign-in rejected")
	// ErrCancelled means the person stopped at the provider.
	ErrCancelled = errors.New("signinflow: sign-in cancelled")
)

// Purpose is what a finished flow may be redeemed for.
type Purpose string

const (
	// PurposeOwner signs in to the console.
	PurposeOwner Purpose = "owner"
	// PurposePortal signs in to the viewer portal.
	PurposePortal Purpose = "viewer-portal"
	// PurposeLink links the provider account to the signed-in viewer.
	PurposeLink Purpose = "link"
)

// Flow describes a pending sign-in: the plugin that runs it, what it is for
// and where the browser goes once the provider answers.
type Flow struct {
	PluginID string
	Purpose  Purpose
	// ViewerID binds a PurposeLink flow to the viewer who started it.
	ViewerID int64
	// Return is an Ether path (never another site) the callback sends the
	// browser back to. The caller builds it.
	Return string
}

// Result is the plugin's answer for a finished flow.
type Result = signinwire.SignInCompleteResponse

type flow struct {
	Flow
	data    string
	state   string
	binding string
	handle  string
	expires time.Time
	claimed bool
	done    bool
	result  Result
	err     error
}

// Pending is a new flow. State goes to the plugin, which sends it through
// the provider. Binding goes to the starting browser in a cookie named by
// CookieKey, which is derived from the handle but cannot redeem it.
type Pending struct {
	State, Binding, CookieKey string
}

// Store keeps pending flows in memory. The zero value is not usable; call New.
type Store struct {
	now      func() time.Time
	mu       sync.Mutex
	byState  map[string]*flow
	byHandle map[string]*flow
}

func New() *Store {
	return &Store{now: time.Now, byState: map[string]*flow{}, byHandle: map[string]*flow{}}
}

func random() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// CookieKey is the part of a handle that names its binding cookie.
func CookieKey(handle string) string {
	if len(handle) > 16 {
		return handle[:16]
	}
	return handle
}

// prune drops expired flows. s.mu must be held.
func (s *Store) prune(now time.Time) {
	for k, f := range s.byHandle {
		if !now.Before(f.expires) {
			delete(s.byHandle, k)
			delete(s.byState, f.state)
		}
	}
}

// Begin registers a flow. The caller then asks the plugin for the provider
// address and keeps the plugin's data with Attach, or drops the flow with
// Cancel when the plugin fails.
func (s *Store) Begin(f Flow) (Pending, error) {
	switch f.Purpose {
	case PurposeOwner, PurposePortal:
		if f.ViewerID != 0 {
			return Pending{}, errors.New("signinflow: sign-in flows have no viewer")
		}
	case PurposeLink:
		if f.ViewerID <= 0 {
			return Pending{}, errors.New("signinflow: link requires a viewer")
		}
	default:
		return Pending{}, errors.New("signinflow: unknown purpose")
	}
	if f.PluginID == "" || !strings.HasPrefix(f.Return, "/") || strings.HasPrefix(f.Return, "//") || strings.ContainsAny(f.Return, "\\\r\n#") {
		return Pending{}, errors.New("signinflow: invalid flow")
	}
	fl := &flow{Flow: f, state: random(), binding: random(), handle: random(), expires: s.now().Add(FlowTTL)}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune(s.now())
	if len(s.byHandle) >= maxFlows {
		return Pending{}, ErrBusy
	}
	s.byState[fl.state] = fl
	s.byHandle[fl.handle] = fl
	return Pending{State: fl.state, Binding: fl.binding, CookieKey: CookieKey(fl.handle)}, nil
}

// Attach keeps the plugin's opaque data for the flow named by state.
func (s *Store) Attach(state, data string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f, ok := s.byState[state]; ok && !f.claimed {
		f.data = data
	}
}

// Cancel drops a flow that never reached the provider.
func (s *Store) Cancel(state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f, ok := s.byState[state]; ok {
		delete(s.byState, state)
		delete(s.byHandle, f.handle)
	}
}

// Claim takes the flow named by state for its callback. bindingFor returns
// the binding this browser kept under a cookie key; a callback from any
// other browser is refused. Every outcome ends the state, so a state is
// used at most once. On success the caller completes the sign-in with the
// plugin and reports the answer with Finish.
func (s *Store) Claim(state string, bindingFor func(cookieKey string) string) (Flow, string, string, error) {
	s.mu.Lock()
	f, ok := s.byState[state]
	if ok {
		delete(s.byState, state)
	}
	s.mu.Unlock()
	if !ok || f.claimed || !s.now().Before(f.expires) {
		return Flow{}, "", "", ErrExpired
	}
	binding := ""
	if bindingFor != nil {
		binding = bindingFor(CookieKey(f.handle))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f.claimed = true
	if subtle.ConstantTimeCompare([]byte(binding), []byte(f.binding)) != 1 {
		// Not this browser's flow: say nothing about it, and leave the
		// handle for the browser that owns it to learn the outcome.
		f.done, f.err = true, ErrRejected
		return Flow{}, "", "", ErrRejected
	}
	return f.Flow, f.data, f.handle, nil
}

// Finish records the plugin's answer for a claimed flow.
func (s *Store) Finish(handle string, result Result, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f, ok := s.byHandle[handle]; ok && f.claimed && !f.done {
		f.done, f.result, f.err = true, result, err
	}
}

// Take returns the result of the flow named by handle once its callback has
// run, and releases it: a handle is redeemed at most once. The binding must
// match the starting browser's, and the purpose (and for links, the viewer)
// must match the flow's.
func (s *Store) Take(handle, binding string, purpose Purpose, viewerID int64) (Result, Flow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.byHandle[handle]
	if !ok || f.Purpose != purpose || f.ViewerID != viewerID {
		return Result{}, Flow{}, ErrExpired
	}
	if subtle.ConstantTimeCompare([]byte(binding), []byte(f.binding)) != 1 {
		return Result{}, Flow{}, ErrRejected
	}
	if !f.done {
		return Result{}, Flow{}, ErrExpired
	}
	delete(s.byHandle, handle)
	delete(s.byState, f.state)
	if !s.now().Before(f.expires) {
		return Result{}, Flow{}, ErrExpired
	}
	if f.err != nil {
		return Result{}, f.Flow, f.err
	}
	return f.result, f.Flow, nil
}
