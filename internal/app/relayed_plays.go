package app

import (
	"net/http"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/mediacheck"
)

// relayedPlays keeps the last answers about live sessions that run on the server for
// Live TV, for the apps that watch them through this one.
type relayedPlays struct {
	mu   sync.Mutex
	byID map[string]*relayedPlay
}

type relayedPlay struct {
	mediacheck.Play
	served time.Time
}

func (p *relayedPlays) serve(keeper mediacheck.Keeper, next http.Handler, w http.ResponseWriter, r *http.Request, id, credential string, remote bool) bool {
	p.mu.Lock()
	play := p.byID[id]
	p.mu.Unlock()
	known := play != nil
	if !known {
		play = &relayedPlay{}
	}
	done := keeper.Serve(next, w, r, &play.Play, credential, remote)
	if !known && !play.Kept() { // anybody can ask for any session
		return done
	}
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if !known && p.byID[id] != nil {
		return done
	}
	for id, other := range p.byID {
		if now.Sub(other.served) >= livetv.LoginPlaceFor {
			delete(p.byID, id)
		}
	}
	if p.byID == nil {
		p.byID = map[string]*relayedPlay{}
	}
	play.served, p.byID[id] = now, play
	return done
}

func (p *relayedPlays) forget() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, play := range p.byID {
		play.Forget()
	}
}
