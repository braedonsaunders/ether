package livetv

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

// A synthetic mix for inspecting conservative decisions, not a prediction
// of the proportion of names that will change on any particular provider.
func TestChannelLabelSample(t *testing.T) {
	doubtful := []string{
		"DE| Rainmere Süd (DVB-T2)",
		"Sport 1 +1 HD",
		"HD Willow",
		"FR | Val d’Or +1 FHD",
		"Blue Lantern HD 2",
		"ES| Radio Monte Claro 103.5 FM HD",
		"24/7 | Pebble Theatre UHD",
		"US| Ridge 1080",
		"UK | VIP Corner HD",
		"Juniper Bay (West) [HEVC]",
		"SE| Lilla Ön – Norrvik 19.30 direkt",
		"IT • Campo 24 +1",
		"PPV 04: Winter Card 29 Dec",
		"SPORT 03 | Otters @ Comets | 29 Dec 1 PM",
		"PPV 02: Otters vs 19:30",
		"AR PPV ٠٣ — متوقف",
		"قناة ٢ +١",
		"US | Opal VIP",
		"Wren +1 [HD]",
		"UK| Sport 1 HD",
	}
	regions := []string{"US", "UK", "FR", "ES", "DE", "SE", "IT", "AR"}
	places := []string{"Elm", "Greywing", "Côte", "Valle", "Äng", "Riva", "Weißtal", "تل", "Niebla", "Îlot", "Marsh", "Hearth", "Cloud", "Dawn", "Quarry", "Dune"}
	types := []string{"TV", "News", "Kids", "Cinéma", "Kino", "Sport", "أخبار", "Folk", "Vista", "Local", "Drama", "Films"}
	editions := []string{"", " +1", " (East)", " Nord", " 2", " HD 3", " +١", " Süd"}
	wrappers := []string{"%s| %s FHD VIP", "[%s] %s • HD", "【%s】 %s UHD", "%s │ %s ᴴᴰ", "%s :: %s 1080p50", "%[2]s [HEVC]", "%[2]s | 720p", "%[2]s 4K", "%[2]s", "%[2]s HD 2", "%s | %s (DVB-T2)", "%[2]s VIP", "%s| Radio %s HD", "24/7 | %[2]s UHD", "%s PPV %s — Offline", "SPORT 09 | %[2]s v Drift | 29 Dec 1 PM"}
	rng := rand.New(rand.NewPCG(2026, 1228))
	pick := func(set []string) string { return set[rng.IntN(len(set))] }
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	const total = 50000
	seen := make(map[string]bool, total)
	var names [total]string
	var groups [total / 250]map[string]int
	for i := 0; i < total; i++ {
		var raw string
		if i < len(doubtful) {
			raw = doubtful[i]
		} else {
			for attempt := 0; attempt < 100; attempt++ {
				name := pick(places) + " " + pick(places) + " " + pick(types) + pick(editions)
				wrap := pick(wrappers)
				if wrap == "%s PPV %s — Offline" {
					name = fmt.Sprintf("%04d", 1+rng.IntN(9999))
				}
				raw = fmt.Sprintf(wrap, pick(regions), name)
				if !seen[raw] {
					break
				}
			}
		}
		if seen[raw] {
			t.Fatalf("duplicate label %q", raw)
		}
		seen[raw] = true
		names[i] = raw
		if i%250 == 0 {
			groups[i/250] = map[string]int{}
		}
	}
	for i, raw := range names {
		g := groups[i/250]
		if proposed := presentation(raw); proposed != nil && !proposed.Heading {
			g[collisionKey(proposed.DisplayName)]++
		}
	}
	var cleaned, already, events, radio, continuous, collision, unclear int
	for i, raw := range names {
		g := groups[i/250]
		l := readChannelLabel(raw, now, time.UTC)
		clean := raw
		if proposed := presentation(raw); proposed != nil && proposed.CleanName && g[collisionKey(proposed.DisplayName)] == 1 {
			clean = proposed.DisplayName
		}
		if i < len(doubtful) {
			t.Logf("example %q → %q", raw, clean)
		}
		switch {
		case clean != raw:
			cleaned++
			if l.Empty || l.EventTitle != "" || clean == "" || readChannelLabel(clean, now, time.UTC).Clean != clean {
				t.Fatalf("unsafe or unstable %q → %q", raw, clean)
			}
		case l.Empty || l.EventTitle != "" || eventSlotPrefix.MatchString(raw) || eventClockHint.MatchString(raw):
			events++
		case l.Radio:
			radio++
		case l.Continuous:
			continuous++
		case l.Clean != raw:
			collision++
		case strings.HasSuffix(raw, " VIP") || strings.HasPrefix(raw, "HD ") || strings.HasSuffix(raw, " 1080"):
			unclear++
			if unclear <= 20 {
				t.Logf("doubtful %q → %q", raw, clean)
			}
		default:
			already++
		}
	}
	t.Logf("%d cleaned, %d unchanged: %d already clean, %d event, %d radio, %d continuous, %d collisions, %d doubtful", cleaned, total-cleaned, already, events, radio, continuous, collision, unclear)
}
