package keep

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// manySiblingTitles is a long series' sibling episode-title list at the cap:
// 512 names, what the resolver puts on a dubbed target.
func manySiblingTitles() []string {
	out := make([]string, 512) // the resolver's bound
	for i := range out {
		out[i] = fmt.Sprintf("The Other Episode Title %03d", i)
	}
	return out
}

// dubbedRow is an eligible episode release whose target is dubbed into
// another language, with the sibling list when listed.
func dubbedRow(i int, listed bool) core.Release {
	r := torrentRow(i+1, fmt.Sprintf("The.Terminal.List.S01E01.Title.%d.1080p.WEB-DL.H.264-GRP.mkv", i))
	r.Info.Seasons, r.Info.Episodes = []int{1}, []int{1}
	r.Target = &core.ReleaseTarget{Season: 1, Episode: 1, ShowYear: 2022, EpisodeTitle: "The Engram", TitleLanguages: []string{"en"}}
	if listed {
		r.Target.OtherEpisodeTitles = manySiblingTitles()
	}
	return r
}

// A long series' dubbed choices store TitleLanguages but not the bounded
// sibling list, so the title's 128 rows fit the 256 KiB limit exactly as they
// do for releases whose target carries neither list; storing the list in
// every choice cut the visible list to a fraction of its rows on a long
// series.
func TestTitleChoicesKeepEveryRowWithoutStoredEpisodeTitleList(t *testing.T) {
	review := func(listed bool) core.KeepReview {
		var r core.KeepReview
		for i := range maxEligible {
			r.Eligible = append(r.Eligible, dubbedRow(i, listed))
		}
		return r
	}
	plainRows, plainChoices := candidateList(review(false), holdings{})
	rows, choices := candidateList(review(true), holdings{})
	if len(plainRows.Eligible) != maxEligible || len(rows.Eligible) != len(plainRows.Eligible) || rows.Omitted != plainRows.Omitted || len(choices) != len(plainChoices) {
		t.Fatalf("listed target kept %d rows (%d omitted) and %d choices, no list kept %d rows (%d omitted) and %d choices",
			len(rows.Eligible), rows.Omitted, len(choices), len(plainRows.Eligible), plainRows.Omitted, len(plainChoices))
	}
	rawRows, rawChoices, err := fitCandidates(&rows, choices)
	if err != nil {
		t.Fatal(err)
	}
	if len(rawRows)+len(rawChoices) > maxCandidateBytes {
		t.Fatalf("stored %d bytes, over the %d byte limit", len(rawRows)+len(rawChoices), maxCandidateBytes)
	}
	if len(mustStoredChoices(t, rawChoices)) != maxEligible {
		t.Fatalf("stored %d choices, want %d", len(mustStoredChoices(t, rawChoices)), maxEligible)
	}
	largest := 0
	for i, c := range choices {
		if c.Choice.Target != plainChoices[i].Choice.Target {
			t.Fatalf("choice %d stored target differs from the target without a list:\nlisted %s\nplain  %s", i, c.Choice.Target, plainChoices[i].Choice.Target)
		}
		if !strings.Contains(c.Choice.Target, `"titleLanguages":["en"]`) {
			t.Fatalf("choice %d lost the dubbed marker: %s", i, c.Choice.Target)
		}
		if strings.Contains(c.Choice.Target, "otherEpisodeTitles") {
			t.Fatalf("choice %d stored the sibling list: %.80s", i, c.Choice.Target)
		}
		largest = max(largest, len(c.Choice.Target))
	}
	t.Logf("stored %d bytes (%d rows + %d choices) for %d title rows; largest choice target %d bytes", len(rawRows)+len(rawChoices), len(rawRows), len(rawChoices), len(rows.Eligible), largest)
}

func choiceTargets(t *testing.T, raw string) []string {
	t.Helper()
	var stored []seasonChoice
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		t.Fatal(err)
	}
	out := make([]string, len(stored))
	for i, c := range stored {
		out[i] = c.Target
	}
	return out
}

func mustStoredChoices(t *testing.T, raw []byte) []candidateChoice {
	t.Helper()
	var out []candidateChoice
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// A season's dubbed pack choices store the same compact target, so each kept
// episode keeps the same rows as it does without the lists.
func TestSeasonChoicesKeepEveryRowWithoutStoredEpisodeTitleList(t *testing.T) {
	run := func(listed bool) (SeasonCandidates, string, int, []string) {
		f := newSeasonFixture(t)
		f.review = func(episodes []core.KeepSeasonEpisode) (out []core.KeepSeasonReview, _ error) {
			for _, e := range episodes {
				var r core.KeepSeasonReview
				for i := range maxEligible {
					row := packRow(1000*e.Title.Episode+i, e.Title.Episode, fmt.Sprintf("Harbour.S01.%s.%d.1080p.WEB.H264-GRP", strings.Repeat("x", 40), i))
					row.Target.TitleLanguages = []string{"en"}
					row.Target.EpisodeTitle = "The Engram"
					if listed {
						row.Target.OtherEpisodeTitles = manySiblingTitles()
					}
					r.Eligible = append(r.Eligible, row)
				}
				out = append(out, r)
			}
			return out, nil
		}
		f.press(1)
		got := f.read(1)
		var choices string
		check(t, f.db.QueryRowContext(t.Context(), `SELECT choices FROM keep_season_candidates WHERE ranked<>'' ORDER BY keep_id LIMIT 1`).Scan(&choices))
		var stored []seasonChoice
		check(t, json.Unmarshal([]byte(choices), &stored))
		return got, choices, len(stored), choiceTargets(t, choices)
	}
	plain, plainChoices, plainN, plainTargets := run(false)
	listed, listedChoices, listedN, listedTargets := run(true)
	if len(plain.Eligible) != maxEligible || len(listed.Eligible) != len(plain.Eligible) || listed.Omitted != plain.Omitted || listedN != plainN {
		t.Fatalf("listed target kept %d rows (%d omitted) and %d choices, no list kept %d rows (%d omitted) and %d choices",
			len(listed.Eligible), listed.Omitted, listedN, len(plain.Eligible), plain.Omitted, plainN)
	}
	for i, target := range listedTargets {
		if !strings.Contains(target, `"titleLanguages":["en"]`) || strings.Contains(target, "otherEpisodeTitles") {
			t.Fatalf("season choice %d target: %.120s", i, target)
		}
	}
	if len(listedChoices) > maxCandidateBytes || len(listedChoices) != len(plainChoices) {
		t.Fatalf("stored season choices exceed %d bytes or differ in size: listed %d, plain %d", maxCandidateBytes, len(listedChoices), len(plainChoices))
	}
	for i, target := range listedTargets {
		if target != plainTargets[i] {
			t.Fatalf("season choice %d stored target differs from the target without a list:\nlisted %s\nplain  %s", i, target, plainTargets[i])
		}
	}
	t.Logf("stored %d bytes for %d season choices", len(listedChoices), listedN)
}
