package mediabrowser

import (
	"net/http"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// answeredByOwner answers a request about a playback that another server of the
// cluster holds. That server gets the app's request as it came in, and checks
// the sign-in and the viewer's access itself.
func (i *instance) answeredByOwner(w http.ResponseWriter, r *http.Request, id string) bool {
	if i.host.ForwardSession == nil {
		return false
	}
	handled, err := i.host.ForwardSession(w, r, id)
	if err == nil {
		return handled
	}
	frontend.SetSessionServerGone(w)
	http.Error(w, "Unavailable", http.StatusServiceUnavailable)
	return true
}
