package trackprefs

import "testing"

func TestPreferredQualityIsSoftWithoutAHeightCap(t *testing.T) {
	for _, tc := range []struct {
		rules  Rules
		valid  bool
		height int
	}{
		{Rules{PreferredQuality: "480p"}, true, 480},
		{Rules{PreferredQuality: "144p"}, true, 144},
		{Rules{PreferredQuality: "1440p"}, true, 1440},
		{Rules{PreferredQuality: "720p", MaxHeight: 720}, true, 0},
		{Rules{PreferredQuality: "720p", MaxHeight: 1080}, false, 0},
		{Rules{PreferredQuality: "auto"}, true, 0},
		{Rules{PreferredQuality: "original"}, true, 0},
		{Rules{PreferredQuality: "999p"}, false, 0},
	} {
		r := Default()
		r.PreferredQuality, r.MaxHeight = tc.rules.PreferredQuality, tc.rules.MaxHeight
		if err := r.Validate(); (err == nil) != tc.valid {
			t.Errorf("%s/%d: valid = %v, want %v", r.PreferredQuality, r.MaxHeight, err == nil, tc.valid)
		}
		if tc.valid {
			if got := r.PreferredSourceHeight(); got != tc.height {
				t.Errorf("%s/%d: preferred height = %d, want %d", r.PreferredQuality, r.MaxHeight, got, tc.height)
			}
		}
	}
}
