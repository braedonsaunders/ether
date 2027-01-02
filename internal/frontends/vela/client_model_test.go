package vela

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/resolver"
)

// Every Apple TV calls itself "Apple TV", so only the hardware model lets an
// owner's rule for the HD box reach a Vela app on one.
func TestVelaModelMatchesAppleTVHDRule(t *testing.T) {
	rules := config.Quality{Rules: []config.QualityRule{{ID: "hd", Devices: []config.DeviceMatch{{Type: "Apple TV HD"}}, MaxHeight: 720}}}
	height := func(model string) int {
		t.Helper()
		device := object{"id": "device", "name": "Apple TV", "platform": "tvos"}
		if model != "" {
			device["model"] = model
		}
		raw, _ := json.Marshal(object{"device": device, "hls": true, "maxHeight": 1080,
			"containers": []string{"mp4"}, "videoCodecs": []string{"h264"}, "audioCodecs": []string{"aac"}})
		var c client
		if err := json.Unmarshal(raw, &c); err != nil {
			t.Fatal(err)
		}
		if got := c.Device.neutral().Model; got != model {
			t.Fatalf("neutral model = %q, want %q", got, model)
		}
		result, err := newCapHarness().i.clientCapabilities(httptest.NewRequest("POST", "/", nil), nil, c)
		if err != nil {
			t.Fatal(err)
		}
		return resolver.ApplyClientRules(rules, result.Client, nil).MaxHeight
	}
	if got := height("AppleTV5,3"); got != 720 {
		t.Errorf("Apple TV HD height = %d, want the rule's 720", got)
	}
	for _, model := range []string{"", "AppleTV14,1"} {
		if got := height(model); got != 1080 {
			t.Errorf("height with model %q = %d, want the declared 1080", model, got)
		}
	}
	bounded := client{Device: device{Model: "AppleTV5,3"}, ProtocolVersions: []int{0}}
	if !boundedPreviewClient(bounded) {
		t.Fatal("a normal model was refused")
	}
	bounded.Device.Model = strings.Repeat("x", 65)
	if boundedPreviewClient(bounded) {
		t.Error("an overlong model was accepted")
	}
}
