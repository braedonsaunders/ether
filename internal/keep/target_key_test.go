package keep

import (
	"reflect"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// Every field of core.ReleaseTarget is classified: "key" fields say which
// title, episode or named file of a release is wanted and are compared by
// TargetKeyOf; a hint, with its reason, cannot move the pick to another
// title or file. A field added to the target without a row fails here.
func TestTargetKeyFields(t *testing.T) {
	const key = "key"
	classes := map[string]string{
		"BroadcastDate": key, "CanonicalSeason": key, "CanonicalEpisode": key, "SeasonSplit": key, "EpisodeOrder": key,
		"FileIndex": key, "ExactFile": key, "FileSelector": key, "AllowNonVideo": key, "Member": key, "MemberIndex": key,
		"Track": key, "MIME": key, "FileName": key, "AbsoluteEpisode": key, "Cour": key, "CourEpisode": key,
		"Season": key, "Episode": key, "PackID": key, "Anime": key, "ThroughNumbered": key,
		"AddonSpecialEpisode": key,          // replaces the episode number of a special (debrid ChooseFile)
		"CrosswalkPack":       "presence",   // compared as set or not; its candidates are catalogue data
		"Aliases":             "alias",      // other numbers of the same canonical episode
		"MovieTitles":         "same-title", // names and year of the same film
		"MovieYear":           "same-title",
		"WantedLanguages":     "ranking", // orders language versions of the same title
		"OriginalLanguage":    "ranking",
		"AddonFile":           "same-title", // the add-on's name for its FileIndex, which is keyed
		"PackTitles":          "ranking",    // orders the files of a pack of several shows, and is not stored
		"ArchivePassword":     "unstored",   // never serialized
		"AirDate":             "check",      // date evidence for the same episode; selection uses the pick's stored target
		"ShowYear":            "check",
		"EpisodeTitle":        "check",
		"ShowTitles":          "check",
		"SpecialTitles":       "check",
		"ExpectedIDs":         "check",
		"ReportedIDs":         "check",
		"SeasonLocal":         "check", // how the release counts the wanted episode, read when it opens
		"TitleLanguages":      "check", // evidence for the open-time file check; cannot name another file
		"OtherEpisodeTitles":  "check", // evidence for the open-time file check, rebuilt from the catalogue; cannot name another file
	}
	typ := reflect.TypeFor[core.ReleaseTarget]()
	for i := range typ.NumField() {
		f := typ.Field(i)
		class, ok := classes[f.Name]
		if !ok {
			t.Errorf("ReleaseTarget.%s has no class: add it to targetKey or say why it cannot change the file", f.Name)
			continue
		}
		delete(classes, f.Name)
		var zero, set core.ReleaseTarget
		nonZero(reflect.ValueOf(&set).Elem().Field(i))
		if changed := TargetKeyOf(&zero) != TargetKeyOf(&set); changed != (class == key || class == "presence") {
			t.Errorf("ReleaseTarget.%s (%s): key changed %v", f.Name, class, changed)
		}
	}
	for name := range classes {
		t.Errorf("class for a field ReleaseTarget no longer has: %s", name)
	}
	if TargetKeyOf(nil) != "" || TargetKeyOf(&core.ReleaseTarget{}) == "" {
		t.Error("a missing target and an empty one must differ")
	}
}

// nonZero sets v to a value other than its zero value.
func nonZero(v reflect.Value) {
	switch v.Kind() {
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int64:
		v.SetInt(3)
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		nonZero(v.Elem())
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		nonZero(v.Index(0))
	case reflect.Struct:
		nonZero(v.Field(0))
	default:
		panic("nonZero: " + v.Kind().String())
	}
}

func TestTargetKeyThroughNumbered(t *testing.T) {
	// The key for this stored beta.1 target must stay byte-for-byte stable.
	const stored = `{"season":2,"episode":5,"absoluteEpisode":70,"packId":"parent"}`
	const old = `{"Season":2,"Episode":5,"CanonicalSeason":0,"CanonicalEpisode":0,"AbsoluteEpisode":70,"Cour":0,"CourEpisode":0,"SeasonSplit":false,"Anime":false,"EpisodeOrder":{"source":"","kind":""},"Crosswalk":false,"PackID":"parent","BroadcastDate":"","FileIndex":null,"MemberIndex":null,"ExactFile":"","Member":"","FileName":"","FileSelector":null,"Track":null,"AllowNonVideo":false,"MIME":"","AddonSpecialEpisode":0}`
	target := core.ReleaseTarget{Season: 2, Episode: 5, AbsoluteEpisode: 70, PackID: "parent"}
	if got, ok := TargetKey(stored); !ok || got != old || TargetKeyOf(&target) != old {
		t.Fatalf("legacy target key changed: %s", got)
	}
	target.ThroughNumbered = true
	if TargetKeyOf(&target) == old {
		t.Fatal("season and series numbering select the same key")
	}
}
