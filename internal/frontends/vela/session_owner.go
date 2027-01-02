package vela

import (
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// requestedSession is the playback session that a request is about, if any.
func requestedSession(path string) string {
	for _, prefix := range []string{"/vela/v0/sessions/", "/sessions/media/", "/vela/v0/disc-sessions/"} {
		if rest, ok := strings.CutPrefix(path, prefix); ok {
			id, _, _ := strings.Cut(rest, "/")
			return id
		}
	}
	return ""
}

func (i *instance) holdsSession(id string) bool {
	if i.discs != nil && i.discs.HasSession(id) {
		return true
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.sessions[id] != nil
}

// answeredByOwner answers a request about a session that another server of the
// cluster holds. It comes before the sign-in and before the request's body is
// read, because that server gets the request as the app has sent it, and does
// all of that itself.
func (i *instance) answeredByOwner(w http.ResponseWriter, r *http.Request) bool {
	if i.host.ForwardSession == nil {
		return false
	}
	id := requestedSession(r.URL.Path)
	if id == "" || i.holdsSession(id) {
		return false
	}
	handled, err := i.host.ForwardSession(w, r, id)
	if err == nil {
		return handled
	}
	frontend.SetSessionServerGone(w)
	send(w, http.StatusServiceUnavailable, object{"error": object{"class": "source", "code": frontend.SessionServerGoneCode, "message": frontend.ErrSessionOwnerGone.Error(), "retry": object{"allowed": true, "afterSeconds": 2, "maxAttempts": 10}}})
	return true
}
