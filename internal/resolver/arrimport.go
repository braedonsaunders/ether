package resolver

import (
	"bytes"
	"context"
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
	"github.com/braedonsaunders/ether/internal/releaseparse"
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

// maxArrFormats bounds the formats of one server, as the import of a guide and
// the scorer bound theirs.
const maxArrFormats = 1000

// ArrImport plans imports from one answer of a server, which it decodes once.
// It is not for use by several goroutines.
type ArrImport struct {
	quality  ArrQuality
	profiles []arrProfile
	formats  map[int]arrFormat
	judged   map[int]arrDefinition
}

type arrDefinition struct {
	def core.CustomFormat
	why string // why Ether cannot match it; "" where it can
}

// Decode reads the answer, both of its lists.
func (q ArrQuality) Decode() (*ArrImport, error) {
	if len(q.Formats) > maxArrFormats {
		return nil, fmt.Errorf("quality profile: %s has more than %d custom formats", q.brand(), maxArrFormats)
	}
	profiles, err := decodeArr[arrProfile](q, q.Profiles)
	if err != nil {
		return nil, err
	}
	formats, err := decodeArr[arrFormat](q, q.Formats)
	if err != nil {
		return nil, err
	}
	a := &ArrImport{quality: q, profiles: profiles, formats: make(map[int]arrFormat, len(formats)), judged: map[int]arrDefinition{}}
	for _, f := range formats {
		a.formats[f.ID] = f
	}
	return a, nil
}

// Plan previews the import of the profile with this id into cfg. The profile
// is put into the form of the guides and imported as one of theirs; it has no
// source a sync could fetch again.
func (a *ArrImport) Plan(ctx context.Context, id string, cfg config.Config) (QualityImportPlan, error) {
	q := a.quality
	at := slices.IndexFunc(a.profiles, func(p arrProfile) bool { return strconv.Itoa(p.ID) == id })
	if at < 0 {
		return QualityImportPlan{}, ErrArrProfileNotFound
	}
	p := a.profiles[at]
	guide, err := json.Marshal(q.guide(p))
	if err != nil {
		return QualityImportPlan{}, err
	}
	imp, err := ImportQualityProfile(guide)
	if err != nil {
		return QualityImportPlan{}, err
	}
	imp.App, imp.ProfileID, imp.withoutFormats = q.App, id, true
	p.setCutoff(&imp)
	found, err := a.addFormats(ctx, &imp, p)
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
	MinFormatScore        int               `json:"minFormatScore"`
	CutoffFormatScore     *int              `json:"cutoffFormatScore,omitempty"`
	MinUpgradeFormatScore *int              `json:"minUpgradeFormatScore,omitempty"`
	Language              string            `json:"language,omitempty"`
	Items                 []arrGuideQuality `json:"items"`
}

// guide is p as a guide writes it: qualities by name and the best first, where
// the API has them by id and the best last. Its cutoff and its formats, which
// are ids of that server, are not in it.
func (q ArrQuality) guide(p arrProfile) arrGuideProfile {
	out := arrGuideProfile{
		Name: p.Name, UpgradeAllowed: p.UpgradeAllowed,
		MinFormatScore: p.MinFormatScore, CutoffFormatScore: p.CutoffFormatScore, MinUpgradeFormatScore: p.MinUpgradeFormatScore,
	}
	if p.Language != nil {
		// A language Ether doesn't know goes by its name, for the warning.
		out.Language = cmpOr(q.languageName(p.Language.ID), p.Language.Name)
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

// setCutoff gives imp the quality p's cutoff is the id of. It never goes by a
// name: a group can have that of another group, or of a quality.
func (p arrProfile) setCutoff(imp *QualityImport) {
	if p.Cutoff == nil {
		return
	}
	until, name := p.cutoff(*p.Cutoff)
	if until == "" {
		until, imp.CutoffWarning = unplacedCutoff(name)
		imp.Warnings = append(imp.Warnings, imp.CutoffWarning)
	}
	if imp.Profile.Upgrade == nil {
		imp.Profile.Upgrade = &core.ProfileUpgrade{}
	}
	imp.Profile.Upgrade.UntilQuality = until
}

// cutoff finds the quality or group of this id. until is the quality in
// Ether's terms, for a group one of its qualities, which stands for all of
// them; it is "" where the profile does not take it or Ether has no equivalent.
func (p arrProfile) cutoff(id int) (until, name string) {
	is := func(item arrQualityItem) bool { return item.Quality != nil && item.Quality.ID == id }
	for _, item := range p.Items {
		var stands []arrQualityItem
		allowed, label := item.Allowed, item.label()
		if is(item) {
			stands = []arrQualityItem{item}
		} else if item.Quality == nil && item.ID > 0 && item.ID == id {
			stands = item.Items
		} else if at := slices.IndexFunc(item.Items, is); at >= 0 {
			stands, label = item.Items[at:at+1], item.Items[at].label()
		} else {
			continue
		}
		if allowed {
			for _, quality := range slices.Backward(stands) {
				if q, _, _, ok := parseImportedQuality(quality.label()); ok {
					return q, label
				}
			}
		}
		return "", cmpOr(strings.TrimSpace(label), strconv.Itoa(id))
	}
	return "", strconv.Itoa(id)
}

// addFormats gives imp the formats p scores and returns their definitions by
// id. The API lists every format of the server in every profile; one that
// scores 0 does nothing and is left out.
func (a *ArrImport) addFormats(ctx context.Context, imp *QualityImport, p arrProfile) (map[string]core.CustomFormat, error) {
	imp.FormatIDs, imp.formatScores, imp.judged = map[string]string{}, map[string]int{}, map[string]string{}
	found := map[string]core.CustomFormat{}
	for _, item := range p.FormatItems {
		if item.Score == 0 {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(imp.FormatIDs) == maxArrFormats {
			return nil, fmt.Errorf("quality profile: too many custom formats")
		}
		id, name := "arr-missing-"+strconv.Itoa(item.Format), item.Name
		if d, ok := a.definition(item.Format); ok {
			id, name = d.def.ID, d.def.Name
			found[id], imp.judged[id] = d.def, d.why
		}
		if _, taken := imp.FormatIDs[name]; taken || name == "" {
			name = strings.TrimSpace(name + " #" + strconv.Itoa(item.Format))
		}
		imp.FormatIDs[name] = id
		imp.formatScores[id] = item.Score
	}
	return found, nil
}

// definition is the server's format with this id, judged once for all of the
// profiles that score it.
func (a *ArrImport) definition(id int) (arrDefinition, bool) {
	if d, ok := a.judged[id]; ok {
		return d, true
	}
	f, ok := a.formats[id]
	if !ok {
		return arrDefinition{}, false
	}
	def, why := a.quality.definition(f)
	if why == "" {
		if _, err := NewFormatScorer([]core.CustomFormat{def}); err != nil {
			why = unsupportedReason(def, err)
		}
	}
	a.judged[id] = arrDefinition{def, why}
	return a.judged[id], true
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
// where the scorer would not say so. The rule: a condition whose value the
// scorer cannot tell apart as that server does refuses the format, plain or
// negated. Left out, or matched by halves, the format would match more than it
// does there; a value that never matches becomes one that always does.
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
			value, ok := arrInt(fields["value"])
			if ok {
				value, ok = q.languageValue(value)
			}
			if ok {
				fields["value"] = rawJSON(value)
			} else {
				refuse("Asks for a language Ether doesn't match")
			}
		case "SourceSpecification":
			// Unknown (0): the scorer has there whatever it has no number for.
			if value, ok := arrInt(fields["value"]); !ok || value == 0 {
				refuse("Asks for a source Ether doesn't match")
			}
		case "QualityModifierSpecification":
			// Only a remux (5) is told apart: a screener (2) counts R5 and
			// workprints in, and the others are not seen at all.
			if value, ok := arrInt(fields["value"]); !ok || value != 5 {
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

// languageValue is a language in the numbers the scorer reads, which are
// Radarr's for every format. Original (-2) is each title's own. Any (-1) is the
// language of no release in either program, and Unknown (0) and a language the
// parser does not know are those of none here, so they cannot be matched.
func (q ArrQuality) languageValue(value int) (int, bool) {
	if value == languageOriginal {
		return value, true
	}
	if q.App == AppSonarr && value > 25 {
		var ok bool
		if value, ok = dictionarryLanguageEnum(sonarrLanguages[value]); !ok {
			return 0, false
		}
	}
	return value, releaseparse.KnownLanguage(starrLanguages[value])
}

// languageName is the language a profile asks for, or "" where Ether has none.
func (q ArrQuality) languageName(id int) string {
	switch id {
	case languageAny:
		return core.ProfileLanguageAny
	case languageOriginal:
		return core.ProfileLanguageOriginal
	}
	if value, ok := q.languageValue(id); ok {
		return starrLanguages[value]
	}
	return ""
}
