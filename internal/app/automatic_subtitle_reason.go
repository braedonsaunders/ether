package app

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// maxSubtitleReason bounds how much of a provider's own answer is logged.
const maxSubtitleReason = 300

// automaticSubtitleReason says why an automatic lookup attached nothing.
// failed is false when the play moved on and there was nothing to fix. A real
// failure is never hidden behind one of those.
func automaticSubtitleReason(err error) (reason string, failed bool) {
	var failures, endings []string
	var visit func(error)
	visit = func(err error) {
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			for _, each := range joined.Unwrap() {
				visit(each)
			}
			return
		}
		var request *url.Error
		text, ended := "", true
		switch {
		case err == nil:
			return
		case errors.Is(err, core.ErrSourceChanged):
			text = "the player changed its copy or subtitle choice"
		case errors.Is(err, core.ErrUnauthorized):
			text = "the viewer can no longer play this title"
		case err == context.DeadlineExceeded:
			text, ended = "it took longer than 45 seconds", false
		case errors.As(err, &request):
			// The address can carry the title and an API key. The host is
			// enough to tell which provider it was.
			text, ended = request.Err.Error(), false
			if u, parseErr := url.Parse(request.URL); parseErr == nil && u.Host != "" {
				text = u.Host + ": " + text
			}
		default:
			text, ended = err.Error(), false
		}
		text = strings.Join(strings.Fields(logredact.String(text)), " ")
		if runes := []rune(text); len(runes) > maxSubtitleReason {
			text = string(runes[:maxSubtitleReason]) + "…"
		}
		list := &failures
		if ended {
			list = &endings
		}
		if !slices.Contains(*list, text) {
			*list = append(*list, text)
		}
	}
	visit(err)
	if len(failures) > 0 {
		return strings.Join(failures, "; "), true
	}
	return strings.Join(endings, "; "), false
}
