package app

import (
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestMissingRunnerCannotMeasureTitle(t *testing.T) {
	if _, err := new(App).measureTitleFile(t.Context(), core.MovieKey(1)); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("missing runner returned %v", err)
	}
}
