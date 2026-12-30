package livetv

import (
	"encoding/csv"
	"os"
	"strings"
	"testing"
	"time"
)

func TestChannelLabelCorpus(t *testing.T) {
	f, err := os.Open("testdata/channel_labels.tsv")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	r := csv.NewReader(f)
	r.Comma = '\t'
	r.FieldsPerRecord = 4
	rows, err := r.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 569 {
		t.Fatalf("got %d cases", len(rows)-1)
	}
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	for i, row := range rows[1:] {
		raw, want, clean := row[1], row[2], row[3]
		if clean == "—" {
			clean = raw
		}
		l := readChannelLabel(raw, now, time.UTC)
		var got []string
		if l.Empty {
			got = append(got, "empty")
		}
		if l.Radio {
			got = append(got, "radio")
		}
		if l.Continuous {
			got = append(got, "continuous")
		}
		if l.EventTitle != "" {
			got = append(got, "event")
		}
		if l.Clean != raw {
			got = append(got, "clean")
		}
		if len(got) == 0 {
			got = append(got, "keep")
		}
		if strings.Join(got, ",") != want || l.Clean != clean || readChannelLabel(l.Clean, now, time.UTC).Clean != clean {
			t.Errorf("line %d %q: got %v %+v, want %s %q", i+2, raw, got, l, want, clean)
		}
	}
}

func TestChannelLabelDecorations(t *testing.T) {
	for _, raw := range []string{"UK| Sport 1 HD", "UK: Sport 1", "[UK] Sport 1", "UK - Sport 1", "(UK) Sport 1", "|UK| Sport 1", "UK ★ Sport 1", "4K| Sport 1", "VIP | Sport 1", "UK-VIP: Sport 1", "UK| VIP| Sport 1", "⚽ Sport 1 ✪"} {
		if got := readChannelLabel(raw, time.Time{}, nil); got.Clean != "Sport 1" || got.Empty || got.EventTitle != "" {
			t.Errorf("%q %+v", raw, got)
		}
	}
	for _, suffix := range []string{"ᴴᴰ", "ᶠᴴᴰ", "ᵁᴴᴰ", "ᴿᴬᵂ", "ʰᵉᵛᶜ", "⁶⁰ᶠᵖˢ", "(DVB-T2)"} {
		if got := readChannelLabel("◉ UK| ● FOXGLOVE "+suffix, time.Time{}, nil); got.Clean != "FOXGLOVE" {
			t.Errorf("%s %+v", suffix, got)
		}
	}
	for raw, want := range map[string]string{"US| Opal VIP": "Opal VIP", "US| Ridge 1080": "Ridge 1080", "24/7 | Pebble Theatre UHD": "Pebble Theatre", "ES| Radio Monte Claro 103.5 FM HD": "Radio Monte Claro 103.5 FM", "IT • Campo 24 +1": "Campo 24 +1"} {
		if got := readChannelLabel(raw, time.Time{}, nil); got.Clean != want {
			t.Errorf("%s %+v", raw, got)
		}
	}
}
