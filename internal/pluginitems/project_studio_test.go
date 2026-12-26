package pluginitems

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// A record label and a game's developer are who made the title, like a studio.
func TestStudiosComeFromLabelAndDeveloper(t *testing.T) {
	for field, want := range map[string]string{
		"studios": `["North House"]`, "publisher": `"North House"`, "label": `"North House"`, "developer": `"North House"`,
	} {
		got := extractStringsFromFields(map[string]json.RawMessage{field: json.RawMessage(want)}, core.StudioFieldKeys...)
		if !slices.Equal(got, []string{"North House"}) {
			t.Errorf("%s: studios = %v", field, got)
		}
	}
}
