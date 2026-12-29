package resolver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func planArr(q ArrQuality, id string, cfg config.Config) (QualityImportPlan, error) {
	arr, err := q.Decode()
	if err != nil {
		return QualityImportPlan{}, err
	}
	return arr.Plan(context.Background(), id, cfg)
}

// arrSpec is one condition as the API sends it: every field an object of its
// own, with more in it than the name and the value.
func arrSpec(implementation string, negate bool, fields ...any) string {
	var list []string
	for i := 0; i < len(fields); i += 2 {
		list = append(list, fmt.Sprintf(`{"order":%d,"name":%q,"label":"L","value":%s,"type":"textbox","advanced":false,"privacy":"normal","isFloat":false}`,
			i/2, fields[i], body(fields[i+1])))
	}
	return fmt.Sprintf(`{"name":"c","implementation":%q,"implementationName":"I","infoLink":"https://example.invalid","negate":%t,"required":true,"fields":[%s]}`,
		implementation, negate, strings.Join(list, ","))
}

func arrFormatJSON(id int, name string, specs ...string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"id":%d,"name":%q,"includeCustomFormatWhenRenaming":false,"specifications":[%s]}`, id, name, strings.Join(specs, ",")))
}

func arrLeaf(id int, name string, allowed bool) string {
	return fmt.Sprintf(`{"quality":{"id":%d,"name":%q,"source":"x","resolution":0},"items":[],"allowed":%t}`, id, name, allowed)
}

func arrGroup(id int, name string, allowed bool, items ...string) string {
	return fmt.Sprintf(`{"name":%q,"items":[%s],"allowed":%t,"id":%d}`, name, strings.Join(items, ","), allowed, id)
}

func arrProfileJSON(id int, name, settings string, items []string, scores string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"id":%d,"name":%q,%s,"items":[%s],"formatItems":[%s]}`, id, name, settings, strings.Join(items, ","), scores))
}

func arrScore(id int, name string, score int) string {
	return fmt.Sprintf(`{"format":%d,"name":%q,"score":%d}`, id, name, score)
}

// The API's list runs from the worst to the best and has its cutoff by id.
func TestArrProfileQualities(t *testing.T) {
	sonarr := []string{
		arrLeaf(0, "Unknown", false), arrLeaf(1, "SDTV", true),
		// The members' own switches do not count there.
		arrGroup(1002, "WEB 1080p", true, arrLeaf(15, "WEBRip-1080p", false), arrLeaf(3, "WEBDL-1080p", true)),
		arrLeaf(7, "Bluray-1080p", false), arrLeaf(20, "Bluray-1080p Remux", true),
	}
	radarr := []string{
		arrLeaf(25, "CAM", true), arrLeaf(2, "DVD", true), arrLeaf(23, "DVD-R", true),
		// Two groups can have one name.
		arrGroup(1001, "Mine", true, arrLeaf(14, "WEBRip-720p", true), arrLeaf(5, "WEBDL-720p", true)),
		arrGroup(1002, "Mine", true, arrLeaf(15, "WEBRip-1080p", true), arrLeaf(3, "WEBDL-1080p", true)),
		arrLeaf(30, "Remux-1080p", true), arrLeaf(31, "Remux-2160p", true), arrLeaf(22, "BR-DISK", true),
	}
	for _, tc := range []struct {
		name, app, settings string
		items               []string
		order               []core.QualityItem
		until, language     string
		warning             string
		skipped             []string
	}{
		{"sonarr group cutoff", AppSonarr, `"cutoff":1002`, sonarr,
			[]core.QualityItem{{Name: "Bluray-1080p Remux", Qualities: []string{"remux-1080"}}, {Name: "WEB 1080p", Qualities: []string{"webdl-1080", "webrip-1080"}}},
			"webdl-1080", "", "Left out SDTV", []string{"SDTV"}},
		{"sonarr quality cutoff", AppSonarr, `"cutoff":20`, sonarr, nil, "remux-1080", "", "", nil},
		{"sonarr cutoff in a group", AppSonarr, `"cutoff":15`, sonarr, nil, "webrip-1080", "", "", nil},
		{"sonarr cutoff not taken", AppSonarr, `"cutoff":1`, sonarr, nil, "unknown:SDTV", "", "Upgrades stop at SDTV", nil},
		{"sonarr cutoff unknown", AppSonarr, `"cutoff":77`, sonarr, nil, "unknown:77", "", "Upgrades stop at 77", nil},
		{"radarr second group of the name", AppRadarr, `"cutoff":1001,"language":{"id":-2,"name":"Original"}`, radarr,
			[]core.QualityItem{{Name: "Remux-2160p", Qualities: []string{"remux-2160"}}, {Name: "Remux-1080p", Qualities: []string{"remux-1080"}},
				{Name: "Mine", Qualities: []string{"webdl-1080", "webrip-1080"}}, {Name: "Mine", Qualities: []string{"webdl-720", "webrip-720"}}, {Name: "DVD", Qualities: []string{"dvd-480"}}},
			"webdl-720", core.ProfileLanguageOriginal, "Left out BR-DISK, DVD-R, CAM", []string{"BR-DISK", "DVD-R", "CAM"}},
		{"radarr group named as a quality", AppRadarr, `"cutoff":30`,
			[]string{arrGroup(1001, "Remux-1080p", true, arrLeaf(5, "WEBDL-720p", true)), arrLeaf(30, "Remux-1080p", true), arrGroup(1002, "Remux-1080p", true, arrLeaf(3, "WEBDL-1080p", true))},
			nil, "remux-1080", "", "", nil},
		{"radarr disabled group of the name", AppRadarr, `"cutoff":1001`,
			[]string{arrGroup(1001, "WEB", false, arrLeaf(5, "WEBDL-720p", true)), arrGroup(1002, "WEB", true, arrLeaf(3, "WEBDL-1080p", true))},
			nil, "unknown:WEB", "", "Upgrades stop at WEB", nil},
		{"radarr unplayable group of the name", AppRadarr, `"cutoff":1001`,
			[]string{arrGroup(1001, "WEB", true, arrLeaf(1, "SDTV", true)), arrGroup(1002, "WEB", true, arrLeaf(3, "WEBDL-1080p", true))},
			nil, "unknown:WEB", "", "Upgrades stop at WEB", nil},
		{"sonarr quality in a disabled group", AppSonarr, `"cutoff":5`,
			[]string{arrGroup(1001, "WEB", false, arrLeaf(5, "WEBDL-720p", true)), arrLeaf(3, "WEBDL-1080p", true)},
			nil, "unknown:WEBDL-720p", "", "Upgrades stop at WEBDL-720p", nil},
		{"sonarr group without a name", AppSonarr, `"cutoff":1002`,
			[]string{arrGroup(1002, "", true, arrLeaf(5, "WEBDL-720p", true)), arrLeaf(3, "WEBDL-1080p", true)},
			nil, "webdl-720", "", "", nil},
		{"sonarr disabled group without a name", AppSonarr, `"cutoff":1002`,
			[]string{arrGroup(1002, "", false, arrLeaf(5, "WEBDL-720p", true)), arrLeaf(3, "WEBDL-1080p", true)},
			nil, "unknown:1002", "", "Upgrades stop at 1002", nil},
		{"radarr brazilian", AppRadarr, `"cutoff":31,"language":{"id":30,"name":"Portuguese (Brazil)"}`, radarr, nil, "remux-2160", "portuguese-brazil", "", nil},
		{"radarr latino", AppRadarr, `"cutoff":31,"language":{"id":37,"name":"Spanish (Latino)"}`, radarr, nil, "remux-2160", "spanish-latino", "", nil},
		{"radarr flemish", AppRadarr, `"cutoff":31,"language":{"id":19,"name":"Flemish"}`, radarr, nil, "remux-2160", "", "The Flemish language requirement is left out", nil},
		{"radarr any language", AppRadarr, `"cutoff":31,"language":{"id":-1,"name":"Any"}`, radarr, nil, "remux-2160", core.ProfileLanguageAny, "", nil},
		{"radarr one language", AppRadarr, `"cutoff":31,"language":{"id":4,"name":"German"}`, radarr, nil, "remux-2160", "german", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := tc.settings + `,"upgradeAllowed":false,"minFormatScore":10,"cutoffFormatScore":500,"minUpgradeFormatScore":3`
			q := ArrQuality{App: tc.app, Profiles: []json.RawMessage{arrProfileJSON(4, "Mine", settings, tc.items, "")}}
			plan, err := planArr(q, "4", config.Config{})
			if err != nil {
				t.Fatal(err)
			}
			p := plan.Profile
			if tc.order != nil && !reflect.DeepEqual(p.QualityOrder, tc.order) {
				t.Errorf("order %+v, want %+v", p.QualityOrder, tc.order)
			}
			if tc.skipped != nil && !slices.Equal(plan.Skipped, tc.skipped) {
				t.Errorf("skipped %v, want %v", plan.Skipped, tc.skipped)
			}
			u := p.Upgrade
			if u.UntilQuality != tc.until || *u.Allowed || *u.UntilScore != 500 || *u.MinScoreGain != 3 || *p.MinCustomFormatScore != 10 {
				t.Errorf("upgrade %+v, minimum %d, want until %q", u, *p.MinCustomFormatScore, tc.until)
			}
			if p.Language != tc.language || plan.App != tc.app || plan.Source != "" {
				t.Errorf("language %q app %q source %q", p.Language, plan.App, plan.Source)
			}
			if !strings.Contains(strings.Join(plan.Warnings, "\n"), tc.warning) {
				t.Errorf("warnings %q lack %q", plan.Warnings, tc.warning)
			}
		})
	}
}

func TestArrProfileRefusals(t *testing.T) {
	hd := []string{arrLeaf(3, "WEBDL-1080p", true)}
	q := ArrQuality{App: AppRadarr, Profiles: []json.RawMessage{
		arrProfileJSON(1, "Discs", `"cutoff":22`, []string{arrLeaf(22, "BR-DISK", true), arrLeaf(3, "WEBDL-1080p", false)}, ""),
		arrProfileJSON(2, "Off", `"cutoff":3`, []string{arrLeaf(3, "WEBDL-1080p", false)}, ""),
		arrProfileJSON(3, "Gone", `"cutoff":3`, hd, arrScore(9, "Deleted", 5)),
	}}
	for id, want := range map[string]string{"1": "can be streamed (BR-DISK)", "2": "no playable qualities enabled"} {
		if _, err := planArr(q, id, config.Config{}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("profile %s: %v, want %q", id, err, want)
		}
	}
	if _, err := planArr(q, "8", config.Config{}); !errors.Is(err, ErrArrProfileNotFound) {
		t.Errorf("absent profile: %v", err)
	}
	plan, err := planArr(q, "3", config.Config{})
	if err != nil || len(plan.Formats) != 1 {
		t.Fatalf("plan %+v, %v", plan, err)
	}
	if f := plan.Formats[0]; f.Name != "Deleted" || f.Status != FormatMissing || f.Reason != "Not found in Radarr" || plan.Unusable != "" || !strings.Contains(strings.Join(plan.Warnings, " "), "1 custom format can't be imported") {
		t.Errorf("format %+v, unusable %q", f, plan.Unusable)
	}
	if err := plan.Apply(&config.Config{}, ""); err != nil {
		t.Errorf("a profile without its formats is not added: %v", err)
	}
	q.Profiles = []json.RawMessage{[]byte(`{"id":"x"}`)}
	if _, err := q.List(); err == nil || !strings.Contains(err.Error(), "Radarr returned an invalid response") {
		t.Errorf("malformed profile: %v", err)
	}
}

// A format is taken with all of its conditions or not at all. Each one that is
// not is also tried negated, where a condition that never matches would become
// one that always does.
func TestArrFormatConditions(t *testing.T) {
	both := []string{AppRadarr, AppSonarr}
	radarr, sonarr := both[:1], both[1:]
	for _, tc := range []struct {
		name   string
		apps   []string
		spec   func(negate bool) string
		reason string // "" is taken
	}{
		{"title", both, specOf("ReleaseTitleSpecification", "value", `\bx265\b`), ""},
		{"group", both, specOf("ReleaseGroupSpecification", "value", "^GRP$"), ""},
		{"edition", radarr, specOf("EditionSpecification", "value", "extended"), ""},
		{"resolution", both, specOf("ResolutionSpecification", "value", 1080), ""},
		{"source", both, specOf("SourceSpecification", "value", 7), ""},
		{"language", both, specOf("LanguageSpecification", "value", 4, "exceptLanguage", false), ""},
		{"language without exception", both, specOf("LanguageSpecification", "value", -2), ""},
		{"size", both, specOf("SizeSpecification", "min", 1.5, "max", 20), ""},
		{"remux", radarr, specOf("QualityModifierSpecification", "value", 5), ""},

		{"screener", radarr, specOf("QualityModifierSpecification", "value", 2), "Asks for a quality modifier"},
		{"unknown source", both, specOf("SourceSpecification", "value", 0), "Asks for a source"},
		{"flemish", both, specOf("LanguageSpecification", "value", 19), "Asks for a language"},
		{"not flemish", both, specOf("LanguageSpecification", "value", 19, "exceptLanguage", true), "Asks for a language"},
		{"any language", both, specOf("LanguageSpecification", "value", -1), "Asks for a language"},
		{"no modifier", radarr, specOf("QualityModifierSpecification", "value", 0), "Asks for a quality modifier"},
		{"regional", radarr, specOf("QualityModifierSpecification", "value", 1), "Asks for a quality modifier"},
		{"raw", radarr, specOf("QualityModifierSpecification", "value", 3), "Asks for a quality modifier"},
		{"disc", radarr, specOf("QualityModifierSpecification", "value", 4), "Asks for a quality modifier"},
		{"year", radarr, specOf("YearSpecification", "min", 1990, "max", 1999), "Uses the release year"},
		{"flags", both, specOf("IndexerFlagSpecification", "value", 1), "Uses indexer flags"},
		{"release type", sonarr, specOf("ReleaseTypeSpecification", "value", 3), "Uses Sonarr's release type"},
		{"new condition", both, specOf("MoonPhaseSpecification", "value", 3), "Unsupported specification"},
		{"new setting", both, specOf("ReleaseTitleSpecification", "value", "x", "caseSensitive", true), "Has a setting Ether doesn't know (caseSensitive)"},
		{"unknown language", both, specOf("LanguageSpecification", "value", 0), "Asks for a language"},
		{"future language", both, specOf("LanguageSpecification", "value", 400), "Asks for a language"},
		{"exception without a value", both, specOf("LanguageSpecification", "value", 4, "exceptLanguage", nil), "Language exception"},
		{"size without a maximum", both, specOf("SizeSpecification", "min", 1), "Needs a minimum and a maximum size"},
		{"size up to nothing", both, specOf("SizeSpecification", "min", 0, "max", 0), "Needs a minimum and a maximum size"},
		{"half a resolution", both, specOf("ResolutionSpecification", "value", 540), "Unsupported resolution 540"},
		{"source of another app", sonarr, specOf("SourceSpecification", "value", 9), "Unsupported source value 9"},
		{"broken pattern", both, specOf("ReleaseTitleSpecification", "value", "("), "Error parsing regexp"},
		{"no value", both, specOf("ReleaseTitleSpecification"), "Invalid regex"},
	} {
		for _, app := range tc.apps {
			for _, negate := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/negate=%t", app, tc.name, negate), func(t *testing.T) {
					q := ArrQuality{App: app,
						Profiles: []json.RawMessage{arrProfileJSON(1, "P", `"cutoff":3`, []string{arrLeaf(3, "WEBDL-1080p", true)},
							arrScore(5, "Tried", 100)+","+arrScore(6, "Other", 7))},
						Formats: []json.RawMessage{
							// A condition that can be matched does not save the format.
							arrFormatJSON(5, "Tried", arrSpec("ReleaseTitleSpecification", false, "value", "a"), tc.spec(negate)),
							arrFormatJSON(6, "Other", arrSpec("ReleaseTitleSpecification", false, "value", "b")),
						}}
					plan, err := planArr(q, "1", config.Config{})
					if err != nil || len(plan.Formats) != 2 || plan.Formats[0].Name != "Tried" {
						t.Fatalf("plan %+v, %v", plan, err)
					}
					f := plan.Formats[0]
					_, scored := plan.Profile.CustomFormatScores[f.ID]
					if tc.reason == "" {
						if f.Status != FormatAdd || !scored || f.Score != 100 || len(plan.Definitions) != 2 {
							t.Fatalf("format %+v, scored %t", f, scored)
						}
						return
					}
					if f.Status != FormatUnsupported || !strings.HasPrefix(f.Reason, tc.reason) || scored || len(plan.Definitions) != 1 {
						t.Fatalf("format %+v, scored %t, want %q", f, scored, tc.reason)
					}
				})
			}
		}
	}
}

func specOf(implementation string, fields ...any) func(bool) string {
	return func(negate bool) string { return arrSpec(implementation, negate, fields...) }
}

// The two programs count languages alike up to 25 and differently from there.
func TestArrFormatLanguages(t *testing.T) {
	for _, tc := range []struct {
		app    string
		value  int
		speaks string // the language of a release the format has to match
	}{
		{AppRadarr, 2, "french"}, {AppSonarr, 2, "french"}, {AppRadarr, 25, "czech"}, {AppSonarr, 25, "czech"},
		{AppRadarr, 26, "hindi"}, {AppSonarr, 26, "arabic"}, {AppRadarr, 27, "romanian"}, {AppSonarr, 27, "hindi"},
		{AppSonarr, 28, "bulgarian"}, {AppSonarr, 29, "malayalam"}, {AppRadarr, 30, "portuguese-brazil"}, {AppSonarr, 30, "ukrainian"},
		{AppSonarr, 31, "slovak"}, {AppSonarr, 32, "thai"}, {AppSonarr, 33, "portuguese-brazil"}, {AppSonarr, 34, "spanish-latino"},
		{AppSonarr, 35, "romanian"}, {AppSonarr, 36, "latvian"}, {AppSonarr, 37, "persian"}, {AppSonarr, 38, "catalan"},
		{AppSonarr, 39, "croatian"}, {AppSonarr, 40, "serbian"}, {AppSonarr, 41, "bosnian"}, {AppSonarr, 42, "estonian"},
		{AppSonarr, 43, "tamil"}, {AppSonarr, 44, "indonesian"}, {AppSonarr, 45, "macedonian"}, {AppSonarr, 46, "slovenian"},
		{AppRadarr, 57, "georgian"}, {AppSonarr, 50, "urdu"}, {AppSonarr, 51, "romansh"}, {AppSonarr, 52, "georgian"}, {AppSonarr, 53, "irish"},
		{AppSonarr, 47, ""}, {AppSonarr, 60, ""},
	} {
		var f arrFormat
		if err := json.Unmarshal(arrFormatJSON(1, "L", arrSpec("LanguageSpecification", false, "value", tc.value, "exceptLanguage", false)), &f); err != nil {
			t.Fatal(err)
		}
		def, why := ArrQuality{App: tc.app}.definition(f)
		if tc.speaks == "" {
			if why == "" {
				t.Errorf("%s language %d is taken", tc.app, tc.value)
			}
			continue
		}
		scorer, err := NewFormatScorer([]core.CustomFormat{def})
		if err != nil || why != "" {
			t.Errorf("%s language %d: %v %q", tc.app, tc.value, err, why)
			continue
		}
		score := func(language string) int {
			release := core.Release{Name: "Example.2020.1080p.WEB-DL", Info: core.ReleaseInfo{Languages: []string{language}}}
			total, _, err := scorer.scoreFormats(release, map[string]int{def.ID: 1}, "")
			if err != nil {
				t.Fatal(err)
			}
			return total
		}
		if score(tc.speaks) != 1 || score("english") != 0 {
			t.Errorf("%s language %d does not match %s alone", tc.app, tc.value, tc.speaks)
		}
	}
}

// What a taken format matches is what it matches there.
func TestArrFormatMatches(t *testing.T) {
	const (
		web       = "Example.2020.1080p.WEB-DL.DDP5.1.H.264-GRP"
		webrip    = "Example.2020.1080p.WEBRip.x264-GRP"
		bluray    = "Example.2020.1080p.BluRay.x264-GRP"
		remux     = "Example.2020.1080p.BluRay.REMUX.AVC.DTS-HD.MA.5.1-GRP"
		uhd       = "Example.2020.2160p.WEB-DL.DDP5.1.H.265-GRP"
		dvd       = "Example.2020.DVDRip.x264-GRP"
		workprint = "Example.2020.WORKPRINT.x264-GRP"
		german    = "Example.2020.GERMAN.1080p.WEB-DL.H.264-GRP"
	)
	one := func(implementation string, fields ...any) func(bool) []string {
		return func(negate bool) []string { return []string{arrSpec(implementation, negate, fields...)} }
	}
	for _, tc := range []struct {
		name, app string
		specs     func(negate bool) []string
		yes, no   []string // what it matches; the other way round when negated
	}{
		{"web", AppRadarr, one("SourceSpecification", "value", 7), []string{web, uhd}, []string{webrip, bluray, remux, dvd, workprint}},
		{"web", AppSonarr, one("SourceSpecification", "value", 3), []string{web, uhd}, []string{webrip, bluray, remux, dvd}},
		{"blu-ray", AppRadarr, one("SourceSpecification", "value", 9), []string{bluray, remux}, []string{web, dvd}},
		{"blu-ray", AppSonarr, one("SourceSpecification", "value", 6), []string{bluray}, []string{remux, web, dvd}},
		{"remux", AppSonarr, one("SourceSpecification", "value", 7), []string{remux}, []string{bluray, web, dvd}},
		{"workprint", AppRadarr, one("SourceSpecification", "value", 4), []string{workprint}, []string{dvd, web}},
		{"remux", AppRadarr, one("QualityModifierSpecification", "value", 5), []string{remux}, []string{bluray, web, dvd, workprint}},
		{"1080p", AppRadarr, one("ResolutionSpecification", "value", 1080), []string{web, remux}, []string{uhd}},
		{"2160p", AppSonarr, one("ResolutionSpecification", "value", 2160), []string{uhd}, []string{web, remux}},
		{"german", AppRadarr, one("LanguageSpecification", "value", 4, "exceptLanguage", false), []string{german}, []string{web}},
		{"german", AppSonarr, one("LanguageSpecification", "value", 4), []string{german}, []string{web}},
		{"not german", AppSonarr, one("LanguageSpecification", "value", 4, "exceptLanguage", true), []string{web}, []string{german}},
		{"original", AppRadarr, one("LanguageSpecification", "value", -2), []string{web}, []string{german}},
	} {
		for _, negate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%s/negate=%t", tc.app, tc.name, negate), func(t *testing.T) {
				match := arrMatcher(t, tc.app, tc.specs(negate)...)
				for _, name := range tc.yes {
					if match(name, 0) == negate {
						t.Errorf("%s: match %t", name, negate)
					}
				}
				for _, name := range tc.no {
					if match(name, 0) != negate {
						t.Errorf("%s: match %t", name, !negate)
					}
				}
			})
		}
	}
	for _, app := range []string{AppRadarr, AppSonarr} {
		for _, negate := range []bool{false, true} {
			match := arrMatcher(t, app, arrSpec("SizeSpecification", negate, "min", 1.5, "max", 20))
			for gib, in := range map[int64]bool{1: false, 2: true, 20: true, 21: false} {
				if match(web, gib<<30) != (in != negate) {
					t.Errorf("%s: %d GiB with negate=%t is wrong", app, gib, negate)
				}
			}
		}
		// Of two conditions of one type that are not required, one is enough;
		// a condition of another type has to match as well.
		optional := func(spec string) string { return strings.Replace(spec, `"required":true`, `"required":false`, 1) }
		match := arrMatcher(t, app, optional(arrSpec("ReleaseGroupSpecification", false, "value", "^GRP$")), optional(arrSpec("ReleaseGroupSpecification", false, "value", "^TEAM$")),
			arrSpec("ResolutionSpecification", false, "value", 1080))
		for name, want := range map[string]bool{web: true, strings.Replace(web, "GRP", "TEAM", 1): true, strings.Replace(web, "GRP", "ELSE", 1): false, uhd: false} {
			if match(name, 0) != want {
				t.Errorf("%s: %s: match %t, want %t", app, name, !want, want)
			}
		}
	}
}

// arrMatcher imports a format with these conditions and scores names with it.
func arrMatcher(t *testing.T, app string, specs ...string) func(name string, size int64) bool {
	t.Helper()
	plan, err := planArr(ArrQuality{App: app,
		Profiles: []json.RawMessage{arrProfileJSON(1, "P", `"cutoff":3`, []string{arrLeaf(3, "WEBDL-1080p", true)}, arrScore(5, "F", 1))},
		Formats:  []json.RawMessage{arrFormatJSON(5, "F", specs...)},
	}, "1", config.Config{})
	if err != nil || len(plan.Definitions) != 1 {
		t.Fatalf("plan %+v, %v", plan.Formats, err)
	}
	scorer, err := NewFormatScorer(plan.Definitions)
	if err != nil {
		t.Fatal(err)
	}
	title := &core.Title{Title: "Example", Language: "en"}
	return func(name string, size int64) bool {
		t.Helper()
		total, _, err := scorer.ScoreForProfile(core.Release{Name: name, Size: size, Info: releaseparse.Parse(name)}, map[string]int{plan.Definitions[0].ID: 1}, title)
		if err != nil {
			t.Fatal(err)
		}
		return total == 1
	}
}

// A server cannot make an import work without end.
func TestArrImportBounds(t *testing.T) {
	items := []string{arrLeaf(3, "WEBDL-1080p", true)}
	q := ArrQuality{App: AppSonarr, Formats: make([]json.RawMessage, maxArrFormats+1)}
	if _, err := q.Decode(); err == nil || !strings.Contains(err.Error(), "Sonarr has more than 1000 custom formats") {
		t.Errorf("too many formats: %v", err)
	}
	scores := make([]string, maxArrFormats+1)
	for i := range scores {
		scores[i] = arrScore(i+1, "F", 1)
	}
	q = ArrQuality{App: AppSonarr, Profiles: []json.RawMessage{arrProfileJSON(1, "P", `"cutoff":3`, items, strings.Join(scores, ","))}}
	if _, err := planArr(q, "1", config.Config{}); err == nil || !strings.Contains(err.Error(), "too many custom formats") {
		t.Errorf("too many scores: %v", err)
	}
	q.Profiles = []json.RawMessage{arrProfileJSON(1, "P", `"cutoff":3`, items, arrScore(1, "F", 1))}
	arr, err := q.Decode()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := arr.Plan(ctx, "1", config.Config{}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
}

// A format that was saved is used as it is, also when it would be refused now.
func TestArrFormatSavedBeforeItsRefusal(t *testing.T) {
	q := ArrQuality{App: AppRadarr,
		Profiles: []json.RawMessage{arrProfileJSON(1, "P", `"cutoff":3`, []string{arrLeaf(3, "WEBDL-1080p", true)}, arrScore(5, "Screener", -50))},
		Formats:  []json.RawMessage{arrFormatJSON(5, "Screener", arrSpec("QualityModifierSpecification", false, "value", 2))}}
	first, err := planArr(q, "1", config.Config{})
	if err != nil || first.Formats[0].Reason == "" {
		t.Fatalf("plan %+v, %v", first.Formats, err)
	}
	cfg := config.Config{}
	cfg.Resolver.CustomFormats = []core.CustomFormat{{ID: first.Formats[0].ID, Name: "Screener", App: AppRadarr}}
	again, err := planArr(q, "1", cfg)
	if err != nil {
		t.Fatal(err)
	}
	if f := again.Formats[0]; f.Status != FormatPresent || f.Reason != "" || f.Score != -50 {
		t.Errorf("format %+v", f)
	}
}

// Ids of formats are those of one server. The same id elsewhere is another
// format, and one that was changed there is not the one imported before.
func TestArrFormatIdentity(t *testing.T) {
	server := func(pattern string) ArrQuality {
		return ArrQuality{App: AppRadarr,
			Profiles: []json.RawMessage{arrProfileJSON(1, "HD", `"cutoff":3`, []string{arrLeaf(3, "WEBDL-1080p", true)},
				arrScore(3, "Codec", 40)+","+arrScore(4, "Unused", 0))},
			Formats: []json.RawMessage{
				arrFormatJSON(3, "Codec", arrSpec("ReleaseTitleSpecification", false, "value", pattern)),
				arrFormatJSON(4, "Unused", arrSpec("ReleaseTitleSpecification", false, "value", "z")),
			}}
	}
	cfg := testCfg()
	kept := len(cfg.Quality.Profiles)
	apply := func(q ArrQuality) QualityImportPlan {
		t.Helper()
		plan, err := planArr(q, "1", cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := plan.Apply(&cfg, ""); err != nil {
			t.Fatal(err)
		}
		return plan
	}
	first := apply(server("x265"))
	if len(first.Formats) != 1 || first.Formats[0].Status != FormatAdd || first.Added() != 1 {
		t.Fatalf("first import %+v", first.Formats)
	}
	// The person changes both, then imports again.
	id := first.Formats[0].ID
	profile, format := &cfg.Quality.Profiles[kept], &cfg.Resolver.CustomFormats[len(cfg.Resolver.CustomFormats)-1]
	profile.MinSizeMBPerMin = 99
	format.Name = "My codec"
	edited, _ := json.Marshal([]any{profile, format})
	again := apply(server("x265"))
	if again.Formats[0].ID != id || again.Formats[0].Status != FormatPresent || again.Profile.Name != "HD (2)" {
		t.Fatalf("second import %+v named %q", again.Formats, again.Profile.Name)
	}
	other := apply(server("x264"))
	if other.Formats[0].ID == id || other.Formats[0].Status != FormatAdd || other.Profile.Name != "HD (3)" {
		t.Fatalf("another server %+v named %q", other.Formats, other.Profile.Name)
	}
	at := slices.IndexFunc(cfg.Resolver.CustomFormats, func(f core.CustomFormat) bool { return f.ID == id })
	if now, _ := json.Marshal([]any{cfg.Quality.Profiles[kept], cfg.Resolver.CustomFormats[at]}); string(now) != string(edited) {
		t.Errorf("importing again changed what was edited:\n%s\n%s", edited, now)
	}
	if p := cfg.Quality.Profiles[kept]; p.Import != nil || cfg.Resolver.CustomFormats[at].ManagedBy != "" {
		t.Errorf("a sync would take the import for a guide's: %+v", p.Import)
	}
	if _, err := NewFormatScorer(cfg.Resolver.CustomFormats); err != nil {
		t.Error(err)
	}
}

func TestPastedArrExportNamesTheImport(t *testing.T) {
	_, err := ImportQualityProfile(arrProfileJSON(1, "P", `"cutoff":3`, []string{arrLeaf(3, "WEBDL-1080p", true)}, ""))
	if err == nil || !strings.Contains(err.Error(), "choose From Sonarr or Radarr instead") {
		t.Fatalf("pasted export: %v", err)
	}
}
