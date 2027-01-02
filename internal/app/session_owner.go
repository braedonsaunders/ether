package app

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterplayback"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/nodewire"
	"github.com/braedonsaunders/ether/internal/nodewire/outbound"
)

// A playback session lives on the server that opened it. Behind a balancer the
// next request of the same app can reach another one, which hands the whole
// request on here. The owner answers it as if the app had asked there: it
// checks the sign-in and the viewer's access itself, and nothing that the first
// server thinks about them travels with it.
const sessionRequestPath = "/cluster/playback/session-request"

const (
	sessionRequestProtocol = "X-Ether-Session-Protocol"
	sessionRequestID       = "X-Ether-Session-ID"
	sessionRequestRefused  = "X-Ether-Session-Refused"
)

// Live TV, conversions and the vault use the same private listener, and a
// request that is handed on can last as long as a film. So these have a limit of
// their own, well below the listener's, and so has one playback.
const (
	privateConnections = 1024
	carriedRequests    = 512
	carriedPerSession  = 16
)

// carriedSessions counts the requests that other servers have handed on.
type carriedSessions struct {
	mu    sync.Mutex
	all   int
	count map[string]int
}

func (c *carriedSessions) begin(session string) (end func(), ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.all >= carriedRequests || session != "" && c.count[session] >= carriedPerSession {
		return nil, false
	}
	if c.count == nil {
		c.count = make(map[string]int)
	}
	c.all++
	c.count[session]++
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.all--
		if c.count[session]--; c.count[session] == 0 {
			delete(c.count, session)
		}
	}, true
}

// sessionAnswerWait is how long the owner may think before its first header. A
// change of quality waits for a new encoder.
const sessionAnswerWait = 2 * time.Minute

// forwardSessionRequest answers r with what node answers. It has written
// nothing when it returns an error.
func (a *App) forwardSessionRequest(w http.ResponseWriter, r *http.Request, node, session string, protocol frontend.Protocol) error {
	if a.deployment == nil || a.deployment.getGuard() == nil {
		return core.ErrNoSessionPeer
	}
	guard := a.deployment.getGuard()
	peer, endpoint, ok := a.fullServerPeer(r.Context(), node)
	if !ok {
		// The caller checks the sealed binding before deciding whether
		// this play can be recovered here.
		return core.ErrNotFound
	}
	origin, err := url.Parse(endpoint)
	if err != nil {
		return core.ErrSessionOwnerGone
	}
	host := origin.Hostname()
	conf, err := guard.ClientTLS(peer, host)
	if err != nil {
		return core.ErrSessionOwnerGone
	}
	transport, err := outbound.New(endpoint, conf, peerConnectLimit, func(ctx context.Context, state tls.ConnectionState) error {
		return guard.RecheckServer(ctx, state, peer, host)
	})
	if err != nil {
		return core.ErrSessionOwnerGone
	}
	defer transport.CloseIdleConnections()
	transport.ResponseHeaderTimeout(sessionAnswerWait)
	origin.Path = sessionRequestPath
	carried := http.Header{}
	if err := clusterplayback.CarryRequest(carried, r); err != nil {
		return core.ErrSessionOwnerGone
	}
	carried.Set(sessionRequestProtocol, string(protocol))
	carried.Set(sessionRequestID, session)
	var failed error
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.URL, p.Out.Host = origin, ""
			maps.Copy(p.Out.Header, carried)
		},
		ModifyResponse: func(resp *http.Response) error {
			if resp.Header.Get(sessionRequestRefused) != "" {
				return errors.New("too many requests handed on already")
			}
			for name := range resp.Header {
				w.Header().Del(name) // the owner's answer counts, not what is set here already
			}
			frontend.TellRelayed(w)
			return nil
		},
		FlushInterval: -1,
		ErrorHandler:  func(_ http.ResponseWriter, _ *http.Request, err error) { failed = err },
	}
	// A failed transport can close the body before the broker learns
	// that it may take over. Keep the original small command available
	// for local authentication after lease expiry.
	request := r
	const commandLimit = 1 << 20
	if a.plays != nil && r.Body != nil && r.Body != http.NoBody && r.ContentLength <= commandLimit &&
		(r.Method == http.MethodPost || r.Method == http.MethodDelete || r.Method == http.MethodPut) {
		body, err := io.ReadAll(io.LimitReader(r.Body, commandLimit+1))
		if err != nil {
			return err
		}
		if len(body) <= commandLimit {
			r.Body.Close()
			r.Body = io.NopCloser(bytes.NewReader(body))
			request = r.Clone(r.Context())
			request.Body = io.NopCloser(bytes.NewReader(body))
		} else {
			r.Body = struct {
				io.Reader
				io.Closer
			}{io.MultiReader(bytes.NewReader(body), r.Body), r.Body}
		}
	}
	proxy.ServeHTTP(w, request)
	if failed != nil && r.Context().Err() == nil {
		a.log.Warn("the server that holds a playback session does not answer", "node", node, "err", failed)
		return errors.Join(core.ErrSessionOwnerGone, failed)
	}
	return nil
}

// receiveSessionRequest answers an app's request that another server handed on.
func (a *App) receiveSessionRequest(w http.ResponseWriter, r *http.Request, peer nodewire.Identity) {
	if a.privateMemberRole(r.Context(), peer, config.RoleServer) != nil {
		// The app behind it has not been judged, so it asks again.
		frontend.SetSessionServerGone(w)
		http.Error(w, "server not accepted", http.StatusServiceUnavailable)
		return
	}
	protocol, session := frontend.Protocol(r.Header.Get(sessionRequestProtocol)), r.Header.Get(sessionRequestID)
	original, err := clusterplayback.CarriedRequest(r)
	// A play that is only being started has no ID yet.
	if err != nil || protocol == "" {
		http.Error(w, "scope", http.StatusBadRequest)
		return
	}
	original.Header.Del(sessionRequestProtocol)
	original.Header.Del(sessionRequestID)
	end, ok := a.carried.begin(session)
	if !ok {
		w.Header().Set(sessionRequestRefused, "1")
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	defer end()
	if a.frontends == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	handler := a.frontends.control.listeners.handlerOf(protocol, original.URL.Path)
	if handler == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	// An app's own request, whichever server it reached first.
	handler.ServeHTTP(w, original.WithContext(frontend.ByViewer(original.Context())))
}
