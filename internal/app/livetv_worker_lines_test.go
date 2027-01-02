package app

import (
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv"
)

// Who says that no line is free reaches the viewer from the server that asked the provider.
func TestAFullLineSaysWhoSaysSoAcrossServers(t *testing.T) {
	err := liveTVFailure(&core.ProviderConnectionCapError{Taken: core.LinesRefused, Cause: livetv.ErrProviderBusy}).err()
	var lines *core.ProviderConnectionCapError
	if !errors.As(err, &lines) || lines.Taken != core.LinesRefused || !errors.Is(err, livetv.ErrProviderBusy) {
		t.Fatalf("arrived as %#v", err)
	}
}
