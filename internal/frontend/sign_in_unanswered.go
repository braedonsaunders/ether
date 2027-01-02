package frontend

import (
	"errors"
	"net/http"

	"github.com/braedonsaunders/ether/internal/core"
)

// PlaybackPolicyUnavailable is the refusal given when a viewer's rules could not
// be read. It says nothing about what they allow.
const PlaybackPolicyUnavailable = core.PlaybackPolicyUnavailable

// SignInUnanswered answers a request whose sign-in could not be looked up, and reports
// whether it did. Nobody has refused such a sign-in: a player tries again after a 503, but
// ends the film for good at a 404, and an app signs its user out at a 401.
func SignInUnanswered(w http.ResponseWriter, err error) bool {
	if !errors.Is(err, ErrIdentityUnavailable) {
		return false
	}
	w.Header().Set("Retry-After", "2")
	http.Error(w, "Sign-in is temporarily unavailable. Try again later.", http.StatusServiceUnavailable)
	return true
}
