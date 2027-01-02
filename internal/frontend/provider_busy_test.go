package frontend

import (
	"fmt"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// "No free connection" says who says so: this server's streams, with who watches where the
// viewer may know it, the provider, or only that it refused beside another stream.
func TestProviderBusyMessageSaysWhoSaysSo(t *testing.T) {
	for want, lines := range map[string]core.ProviderConnectionCapError{
		"This server is using every connection of this TV source (2).": {Taken: core.LinesHere, Max: 2},
		"are in use: News, Sam: Sport.":                                {Taken: core.LinesHere, Max: 2, Watching: []string{"News", "Sam: Sport"}},
		"The TV provider says all its connections are in use (3/3).":   {Taken: core.LinesProvider, Max: 3, InUse: 3},
		"The TV provider says all its connections are in use.":         {Taken: core.LinesProvider},
		"The TV provider refused this channel":                         {Taken: core.LinesRefused, Max: 1},
		"All connections of this TV source are in use.":                {},
	} {
		lines.Cause = core.ErrStreamLimit
		err := fmt.Errorf("tune: %w", &lines)
		_, _, played := PlaybackSourceProblem(err)
		for _, got := range []string{ProviderBusyMessage(err), played} {
			if !strings.Contains(got, want) {
				t.Errorf("%+v says %q, want %q", lines, got, want)
			}
		}
	}
	for _, language := range []string{"de", "ja", "cs"} {
		lines := &core.ProviderConnectionCapError{Taken: core.LinesHere, Max: 2, Cause: core.ErrStreamLimit}
		if got := ProviderBusyMessage(lines, language); strings.Contains(got, "%") || !strings.Contains(got, "2") {
			t.Errorf("%s: %q", language, got)
		}
	}
}
