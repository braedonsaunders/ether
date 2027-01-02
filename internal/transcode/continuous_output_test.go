package transcode

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestOnlyTheHTTPOutputIsContinuous(t *testing.T) {
	if !core.ContinuousOutput(&httpSession{}) {
		t.Fatal("an HTTP output is one long response")
	}
	if core.ContinuousOutput(&Session{}) {
		t.Fatal("a segmented output is not one long response")
	}
	if core.ContinuousOutput(nil) {
		t.Fatal("a missing output is not one long response")
	}
}
