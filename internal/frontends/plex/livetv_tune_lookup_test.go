package plex

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
)

type tuneLookupTrace struct {
	frontend.LiveTV
	lookupOnly bool
}

func (trace *tuneLookupTrace) AllowedChannel(ctx context.Context, u *frontend.User, id string) (frontend.LiveTVChannel, error) {
	trace.lookupOnly = frontend.LiveTuneLookup(ctx)
	return trace.LiveTV.AllowedChannel(ctx, u, id)
}

func TestLiveTuneLookupNeedsOnlyID(t *testing.T) {
	f, service, c := liveFixture(t)
	trace := &tuneLookupTrace{LiveTV: service.Frontend()}
	f.srv.setLiveTV(trace)
	r := httptest.NewRequest(http.MethodPost, "/livetv/dvrs/1/channels/"+url.PathEscape(c.ID)+"/tune", nil)
	r.Header.Set("X-Plex-Token", ownerToken)
	r.Header.Set("X-Plex-Client-Identifier", "client-1")
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK || !trace.lookupOnly {
		t.Fatalf("tune status %d, ID lookup %v", rec.Code, trace.lookupOnly)
	}
}
