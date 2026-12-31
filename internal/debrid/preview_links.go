package debrid

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

// Previews of plain media links (Payload.MediaLink) go by the rules of a debrid
// title. This file says which service a link counts for, and what the link's
// plays have under way, which the gates of the debrid services do not see.

// debridDomains are the names that belong to a debrid service. Its API and its
// download servers are below them.
var debridDomains = map[string]string{
	"real-debrid.com": config.DebridRealDebrid,
	"alldebrid.com":   config.DebridAllDebrid,
	"premiumize.me":   config.DebridPremiumize,
	"torbox.app":      config.DebridTorBox,
	"torrin.app":      config.DebridTorrin,
	"debrid-link.com": config.DebridDebridLink,
	"offcloud.com":    config.DebridOffcloud,
	"easydebrid.com":  config.DebridEasyDebrid,
	"debrider.app":    config.DebridDebrider,
}

func debridHostKind(host string) string {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if torBoxCDNHost(host) {
		return config.DebridTorBox
	}
	for domain, kind := range debridDomains {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return kind
		}
	}
	return ""
}

// previewRoute is the service that a file's previews count for. Without a key
// the file gets none but from what is here.
type previewRoute struct {
	mediaRoute
	account *entry // whose pauses count, nil for a link to no configured service
	link    bool
	pauses  string // of the link's host, by this name
	film    Payload
}

func (e *Engine) previewRoute(p Payload) previewRoute {
	return e.previewRouteOf(p).of(p)
}

// of is the route for p. The service behind a folder shares nothing with the debrid
// service or the links on the same server.
func (r previewRoute) of(p Payload) previewRoute {
	if p.folder != nil && r.key != "" {
		key := p.limitKey(r.key)
		return previewRoute{mediaRoute{key, "media link"}, nil, true, folderPauses, p}
	}
	r.film = p
	return r
}

func (e *Engine) previewRouteOf(p Payload) previewRoute {
	if !p.MediaLink {
		if account := e.svc.previewAccount(p); account != nil {
			return previewRoute{mediaRoute: configuredMediaRoute(account.config()), account: account}
		}
		return previewRoute{}
	}
	if !e.previewLinks || !p.IsDirect() || e.svc == nil || e.svc.clusterNode() != nil {
		return previewRoute{}
	}
	for _, raw := range []string{p.URL, p.Link} {
		if route, ok := e.debridRoute(raw); ok {
			return route
		}
	}
	// The address in the owner's file stays when the server names a new one.
	server := dialAddr(p.Link)
	return previewRoute{mediaRoute: mediaRoute{server, "media link"}, link: true}
}

// debridRoute is the debrid service that a link's address belongs to.
func (e *Engine) debridRoute(raw string) (previewRoute, bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return previewRoute{}, false
	}
	kind := debridHostKind(u.Hostname())
	for _, account := range e.svc.active() {
		cfg := account.config()
		if cfg.Kind == kind || cfg.Kind == config.DebridDebridge && dialAddr(cfg.BaseURL) == dialAddr(raw) {
			return previewRoute{mediaRoute: configuredMediaRoute(cfg), account: account, link: true}, true
		}
	}
	name, _ := kindLabel(kind)
	return previewRoute{mediaRoute: mediaRoute{kind, name}, link: true}, kind != ""
}

// previewRoute keeps its answer while a play looks for the link's new target.
func (f *remoteFile) previewRoute() previewRoute {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pl.directUnresolved && f.linkRoute.key != "" {
		return f.linkRoute
	}
	route := f.e.previewRoute(f.pl)
	if route.link {
		f.linkRoute = route
	}
	return route
}

// at is the service behind an address that a request of this file came to. A link
// can lead to a debrid service, any other server counts for the link itself.
func (r previewRoute) at(e *Engine, raw string) previewRoute {
	if r.link {
		if route, ok := e.debridRoute(raw); ok {
			return route.of(r.film)
		}
	}
	return r
}

// mayAsk reports that nothing speaks against the host of raw.
func (r previewRoute) mayAsk(e *Engine, raw string) bool {
	return (r.account == nil || r.account.blocked(e.now()) == nil && e.previewHost(r.account.config().ID, raw)) &&
		(!r.link || e.previewHost(r.pauses, raw))
}

// linkHops lets a preview follow a redirect as the link's plays do, three times at most.
func linkHops(hc *http.Client, admit func(raw string) bool) *http.Client {
	client := *hc
	play := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > 3 {
			return http.ErrUseLastResponse
		}
		if err := play(req, via); err != nil {
			return err
		}
		if !admit(req.URL.String()) {
			return http.ErrUseLastResponse
		}
		return nil
	}
	return &client
}

// linkPlays counts the requests of plays on plain media links.
type linkPlays struct {
	mu   sync.Mutex
	open map[string]int // by dialAddr
	sent []linkRequest  // to TorBox in the last minute, oldest first
}

type linkRequest struct {
	host string
	at   time.Time
}

// beginLinkRequest counts one request of a play until its body is closed. It never waits.
func (e *Engine) beginLinkRequest(ctx context.Context) func() {
	p, _ := ctx.Value(directKey{}).(Payload)
	route := e.previewRoute(p)
	if !route.link {
		return func() {}
	}
	l, addr, now := &e.linkPlays, p.limitKey(dialAddr(p.URL)), e.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.open == nil {
		l.open = make(map[string]int)
	}
	l.open[addr]++
	if u, err := url.Parse(p.URL); err == nil && route.key == config.DebridTorBox {
		l.pruneLocked(now)
		l.sent = append(l.sent, linkRequest{torBoxMediaHostKey(u), now})
	}
	return sync.OnceFunc(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.open[addr]--; l.open[addr] <= 0 {
			delete(l.open, addr)
		}
	})
}

func (l *linkPlays) pruneLocked(now time.Time) {
	old := 0
	for old < len(l.sent) && now.Sub(l.sent[old].at) >= torBoxRequestWindow {
		old++
	}
	l.sent = append(l.sent[:0], l.sent[old:]...)
}

func (l *linkPlays) running(addr string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.open[addr]
}

func (l *linkPlays) recent(host string, now time.Time) (n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pruneLocked(now)
	for _, r := range l.sent {
		if r.host == host {
			n++
		}
	}
	return n
}

// linkRefused tells the previews that a play of a plain media link was refused, as
// mediaRequestLogger does for a debrid title.
func (e *Engine) linkRefused(p Payload, resp *http.Response) {
	if route := e.previewRoute(p); route.link && mediaRefused(resp) {
		e.previewRefusal(route, resp)
	}
}

// previewRefusal pauses the previews of the file's service, and of the one that a
// redirect led to.
func (e *Engine) previewRefusal(film previewRoute, resp *http.Response) (from previewRoute, until time.Time, named bool) {
	from = film
	if resp.Request != nil {
		from = film.at(e, resp.Request.URL.String())
	}
	if from.key != film.key {
		e.previewPace.refused(film.key, resp, e.now())
	}
	until, named = e.previewPace.refused(from.key, resp, e.now())
	return from, until, named
}

// A server of plain links is kept by its host and port, a debrid service by its kind.
func isLinkKey(key string) bool { return strings.Contains(key, ":") && !strings.Contains(key, "|") }

const maxLinkHolds = 256

// forgetLinks bounds the servers that are remembered for a refusal. Those whose
// pause ended first go.
func (p *previewPace) forgetLinks() {
	for {
		var first any
		var until time.Time
		n := 0
		p.services.Range(func(key, value any) bool {
			hold := value.(*previewHold)
			if at := hold.until.Load(); hold.link && at != nil {
				if n++; first == nil || at.Before(until) {
					first, until = key, *at
				}
			}
			return true
		})
		if n <= maxLinkHolds {
			return
		}
		p.services.Delete(first)
	}
}

// otherLink reports that p leads to another link, to another version of the file behind
// it, or that only one of the two is a plain link. The opened file goes on for its play. What is in the caches stays.
func (f *remoteFile) otherLink(p Payload) bool {
	now, _ := f.payload()
	return now.MediaLink != p.MediaLink || p.MediaLink && (now.Link != p.Link || now.LinkVersion != p.LinkVersion)
}

// linkVersion tells versions of the file behind a link apart, as far as its server
// does. The date counts only without a strong ETag: servers of one name can differ in it.
func linkVersion(h http.Header) string {
	if tag := h.Get("ETag"); strings.HasPrefix(tag, `"`) {
		return shortHash("tag %s", tag)
	}
	if modified := h.Get("Last-Modified"); modified != "" {
		return shortHash("date %s", modified)
	}
	return ""
}

// LinkRevision implements core.LinkedSource.
func (s *httpSource) LinkRevision() string {
	p, _ := s.f.payload()
	switch {
	case p.MediaLink:
		return shortHash("%q %d %q", p.Link, p.Size, p.LinkVersion)
	case p.InfoHash != "":
		return shortHash("%q %q %d", strings.ToLower(p.InfoHash), p.Path, p.Size)
	}
	return ""
}

func shortHash(format string, args ...any) string {
	sum := sha256.Sum256(fmt.Appendf(nil, format, args...))
	return hex.EncodeToString(sum[:16])
}
