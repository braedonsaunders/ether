package resolver

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// ErrArrProfileNotFound means the connection has no quality profile of that id.
var ErrArrProfileNotFound = errors.New("quality profile: the connection has no such profile")

// ArrQuality is what one Radarr or Sonarr says of its quality profiles: the
// entries of /api/v3/qualityprofile and /api/v3/customformat as they came.
// A profile names its formats by an id of that server, so one is of no use
// without the other.
type ArrQuality struct {
	App      string // AppRadarr or AppSonarr
	Profiles []json.RawMessage
	Formats  []json.RawMessage
}

type arrProfile struct {
	ID                    int              `json:"id"`
	Name                  string           `json:"name"`
	UpgradeAllowed        *bool            `json:"upgradeAllowed"`
	Cutoff                *int             `json:"cutoff"` // the id of a quality or a group
	MinFormatScore        int              `json:"minFormatScore"`
	CutoffFormatScore     *int             `json:"cutoffFormatScore"`
	MinUpgradeFormatScore *int             `json:"minUpgradeFormatScore"`
	Language              *arrNamed        `json:"language"` // Radarr only
	Items                 []arrQualityItem `json:"items"`
	FormatItems           []struct {
		Format int    `json:"format"`
		Name   string `json:"name"`
		Score  int    `json:"score"`
	} `json:"formatItems"`
}

type arrNamed struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// arrQualityItem is a quality, or a group with an id and a name of its own.
type arrQualityItem struct {
	arrNamed
	Quality *arrNamed        `json:"quality"`
	Allowed bool             `json:"allowed"`
	Items   []arrQualityItem `json:"items"`
}

func (i arrQualityItem) label() string {
	if i.Quality != nil {
		return i.Quality.Name
	}
	return i.Name
}

type arrFormat struct {
	ID             int    `json:"id"`
	Name           string `json:"name"`
	Specifications []struct {
		Name           string `json:"name"`
		Implementation string `json:"implementation"`
		Negate         bool   `json:"negate"`
		Required       bool   `json:"required"`
		Fields         []struct {
			Name  string          `json:"name"`
			Value json.RawMessage `json:"value"`
		} `json:"fields"`
	} `json:"specifications"`
}

func (q ArrQuality) brand() string {
	if q.App == AppSonarr {
		return "Sonarr"
	}
	return "Radarr"
}

func decodeArr[T any](q ArrQuality, raw []json.RawMessage) ([]T, error) {
	out := make([]T, len(raw))
	for i, entry := range raw {
		if err := json.Unmarshal(entry, &out[i]); err != nil {
			return nil, fmt.Errorf("quality profile: %s returned an invalid response", q.brand())
		}
	}
	return out, nil
}

// List names the profiles, each with the number of formats it scores.
func (q ArrQuality) List() ([]TrashProfile, error) {
	profiles, err := decodeArr[arrProfile](q, q.Profiles)
	if err != nil {
		return nil, err
	}
	out := make([]TrashProfile, 0, len(profiles))
	for _, p := range profiles {
		item := TrashProfile{ID: strconv.Itoa(p.ID), Name: p.Name}
		for _, f := range p.FormatItems {
			if f.Score != 0 {
				item.Formats++
			}
		}
		out = append(out, item)
	}
	return out, nil
}

// Plan previews the import of the profile with this id into cfg. The profile
// is put into the form of the guides and imported as one of theirs; it has no
// source a sync could fetch again.
func (q ArrQuality) Plan(id string, cfg config.Config) (QualityImportPlan, error) {
	profiles, err := decodeArr[arrProfile](q, q.Profiles)
	if err != nil {
		return QualityImportPlan{}, err
	}
	at := slices.IndexFunc(profiles, func(p arrProfile) bool { return strconv.Itoa(p.ID) == id })
	if at < 0 {
		return QualityImportPlan{}, ErrArrProfileNotFound
	}
	guide, err := json.Marshal(profiles[at].guide())
	if err != nil {
		return QualityImportPlan{}, err
	}
	imp, err := ImportQualityProfile(guide)
	if err != nil {
		return QualityImportPlan{}, err
	}
	imp.App, imp.ProfileID = q.App, id
	found, err := q.addFormats(&imp, profiles[at])
	if err != nil {
		return QualityImportPlan{}, err
	}
	plan := PlanQualityImport(imp, q.App, found, cfg)
	for i := range plan.Formats {
		if plan.Formats[i].Status == FormatMissing {
			plan.Formats[i].Reason = "Not found in " + q.brand()
		}
	}
	return plan, nil
}

type arrGuideQuality struct {
	Name    string   `json:"name"`
	Allowed bool     `json:"allowed"`
	Items   []string `json:"items,omitempty"`
}

type arrGuideProfile struct {
	Name                  string            `json:"name"`
	UpgradeAllowed        *bool             `json:"upgradeAllowed,omitempty"`
	Cutoff                string            `json:"cutoff,omitempty"`
	MinFormatScore        int               `json:"minFormatScore"`
	CutoffFormatScore     *int              `json:"cutoffFormatScore,omitempty"`
	MinUpgradeFormatScore *int              `json:"minUpgradeFormatScore,omitempty"`
	Language              string            `json:"language,omitempty"`
	Items                 []arrGuideQuality `json:"items"`
}

// guide is p as a guide writes it, without its formats: qualities by name and
// the best first, where the API has them by id and the best last.
func (p arrProfile) guide() arrGuideProfile {
	out := arrGuideProfile{
		Name: p.Name, UpgradeAllowed: p.UpgradeAllowed, Cutoff: p.cutoffName(),
		MinFormatScore: p.MinFormatScore, CutoffFormatScore: p.CutoffFormatScore, MinUpgradeFormatScore: p.MinUpgradeFormatScore,
	}
	if p.Language != nil {
		out.Language = p.Language.Name
	}
	for _, item := range slices.Backward(p.Items) {
		quality := arrGuideQuality{Name: item.label(), Allowed: item.Allowed}
		// Only the group's own switch counts there, not those of its members.
		for _, member := range slices.Backward(item.Items) {
			quality.Items = append(quality.Items, member.label())
		}
		out.Items = append(out.Items, quality)
	}
	return out
}

// cutoffName is the name of the quality or group p's cutoff is the id of. For
// a group it is one of its qualities, which stands for all of them, because
// two groups can have the same name. An id p does not have stays a number.
func (p arrProfile) cutoffName() string {
	if p.Cutoff == nil {
		return ""
	}
	id := *p.Cutoff
	is := func(item arrQualityItem) bool { return item.Quality != nil && item.Quality.ID == id }
	for _, item := range p.Items {
		if is(item) {
			return item.label()
		}
		if item.Quality == nil && item.ID == id {
			for _, member := range slices.Backward(item.Items) {
				if _, _, _, ok := parseImportedQuality(member.label()); ok && item.Allowed {
					return member.label()
				}
			}
			return item.Name
		}
		if at := slices.IndexFunc(item.Items, is); at >= 0 {
			return item.Items[at].label()
		}
	}
	return strconv.Itoa(id)
}

// addFormats gives imp the formats p scores and returns their definitions by
// id. The API lists every format of the server in every profile; one that
// scores 0 does nothing and is left out.
func (q ArrQuality) addFormats(imp *QualityImport, p arrProfile) (map[string]core.CustomFormat, error) {
	formats, err := decodeArr[arrFormat](q, q.Formats)
	if err != nil {
		return nil, err
	}
	byID := make(map[int]arrFormat, len(formats))
	for _, f := range formats {
		byID[f.ID] = f
	}
	imp.FormatIDs, imp.formatScores, imp.refused = map[string]string{}, map[string]int{}, map[string]string{}
	found := map[string]core.CustomFormat{}
	for _, item := range p.FormatItems {
		if item.Score == 0 {
			continue
		}
		id, name := "arr-missing-"+strconv.Itoa(item.Format), item.Name
		if f, ok := byID[item.Format]; ok {
			def, why := q.definition(f)
			id, name = def.ID, def.Name
			found[id] = def
			if why != "" {
				imp.refused[id] = why
			}
		}
		if _, taken := imp.FormatIDs[name]; taken || name == "" {
			name = strings.TrimSpace(name + " #" + strconv.Itoa(item.Format))
		}
		imp.FormatIDs[name] = id
		imp.formatScores[id] = item.Score
	}
	return found, nil
}

// arrFormatFields are the fields of each condition Ether can match. Another
// field would narrow the condition in a way that goes unseen.
var arrFormatFields = map[string][]string{
	"ReleaseTitleSpecification":    {"value"},
	"ReleaseGroupSpecification":    {"value"},
	"EditionSpecification":         {"value"},
	"ResolutionSpecification":      {"value"},
	"SourceSpecification":          {"value"},
	"QualityModifierSpecification": {"value"},
	"LanguageSpecification":        {"value", "exceptLanguage"},
	"SizeSpecification":            {"min", "max"},
}

// definition is f as Ether keeps a format, and why Ether cannot match it,
// where it is not the scorer that says so. Such a condition cannot be left out
// or matched by halves: without it, or negated, the format would match more
// than it does there.
//
// Ids of two servers mean nothing to each other, so the id is made of what the
// format is. The same format of two servers is one here, and a format that was
// changed there is another than the one imported before.
func (q ArrQuality) definition(f arrFormat) (core.CustomFormat, string) {
	def := core.CustomFormat{Name: strings.TrimSpace(f.Name), App: q.App}
	why := ""
	refuse := func(reason string) {
		if why == "" {
			why = reason
		}
	}
	for _, s := range f.Specifications {
		fields := make(map[string]json.RawMessage, len(s.Fields))
		known, matched := arrFormatFields[s.Implementation]
		for _, field := range s.Fields {
			value := bytes.TrimSpace(field.Value)
			if len(value) == 0 {
				value = []byte("null") // the API leaves out what has no value
			}
			fields[field.Name] = value
			if matched && !slices.Contains(known, field.Name) {
				refuse(fmt.Sprintf("Has a setting Ether doesn't know (%s)", field.Name))
			}
		}
		switch s.Implementation {
		case "LanguageSpecification":
			value, ok := q.languageValue(fields["value"])
			if ok {
				fields["value"] = rawJSON(value)
			} else {
				refuse("Asks for a language Ether doesn't match")
			}
		case "QualityModifierSpecification":
			// Of the modifiers a release's name only shows a screener (2)
			// and a remux (5).
			if value, ok := arrInt(fields["value"]); !ok || value != 2 && value != 5 {
				refuse("Asks for a quality modifier Ether doesn't match")
			}
		case "SizeSpecification":
			var low, high *float64
			if json.Unmarshal(fields["min"], &low) != nil || json.Unmarshal(fields["max"], &high) != nil ||
				low == nil || high == nil || *high <= 0 {
				refuse("Needs a minimum and a maximum size")
			}
		}
		def.Specifications = append(def.Specifications, core.FormatSpecification{
			Name: s.Name, Implementation: s.Implementation, Negate: s.Negate, Required: s.Required, Fields: fields,
		})
	}
	// Nothing in it can fail to encode but a field, which was decoded above.
	raw, _ := json.Marshal(def)
	sum := sha256.Sum256(raw)
	def.ID = "arr-" + hex.EncodeToString(sum[:16])
	return def, why
}

func arrInt(raw json.RawMessage) (int, bool) {
	var value *int
	if json.Unmarshal(raw, &value) != nil || value == nil {
		return 0, false
	}
	return *value, true
}

// sonarrLanguages are the languages Sonarr has under another number than
// Radarr. Up to 25 both count alike.
var sonarrLanguages = map[int]string{
	26: "Arabic", 27: "Hindi", 28: "Bulgarian", 29: "Malayalam", 30: "Ukrainian", 31: "Slovak", 32: "Thai",
	33: "Portuguese (Brazil)", 34: "Spanish (Latino)", 35: "Romanian", 36: "Latvian", 37: "Persian", 38: "Catalan",
	39: "Croatian", 40: "Serbian", 41: "Bosnian", 42: "Estonian", 43: "Tamil", 44: "Indonesian", 45: "Macedonian",
	46: "Slovenian", 50: "Urdu", 51: "Romansh", 52: "Georgian", 53: "Irish",
}

// languageValue is a language condition's value in the numbers the scorer
// reads, which are Radarr's for every format. Ether never calls a release's
// language unknown (0), so that cannot be matched.
func (q ArrQuality) languageValue(raw json.RawMessage) (int, bool) {
	value, ok := arrInt(raw)
	if !ok || value == 0 {
		return 0, false
	}
	if q.App == AppSonarr && value > 25 {
		return dictionarryLanguageEnum(sonarrLanguages[value])
	}
	return value, knownLanguageValue(value)
}
