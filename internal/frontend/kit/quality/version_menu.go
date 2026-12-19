package quality

import (
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func versionReady(v core.ReleaseVariant) bool {
	return v.Availability == core.VersionInstant || v.Availability == core.VersionCached
}

func versionMenuHeight(v core.ReleaseVariant) int {
	if video := v.Info.Video(); video != nil && (video.Width > 0 || video.Height > 0) {
		return core.ResolutionTier(video.Width, video.Height)
	}
	return v.Release.Info.ResolutionTier()
}

// CompactVersionMenuLabel uses the resolution supplied by a client's picker
// suffix when present. The suffix also distinguishes otherwise identical rows.
func CompactVersionMenuLabel(v core.ReleaseVariant, language, resolutionSuffix string, showReadiness bool, used map[string]bool) string {
	locale := rowtext.Locale(language)
	word := func(source string) string {
		return (&rowtext.Message{Source: source}).Render(locale, source)
	}
	var readiness string
	if showReadiness {
		switch {
		case versionReady(v):
			readiness = word(extend.T("Ready").Source)
		case v.Availability == core.VersionUnavailable:
			readiness = word(extend.T("Unavailable").Source)
		default:
			readiness = word(extend.T("Needs download").Source)
		}
	}
	if v.ID == core.MoreVersionsSelector || v.ID == core.VersionCopySelector {
		label := VariantLabel(v)
		if v.ID == core.MoreVersionsSelector {
			label = MoreVersionsLabel(locale)
		}
		if readiness != "" {
			label += " · " + readiness
		}
		return label
	}
	info := v.Release.Info
	placeholder := v.Release.ID == "" || strings.HasPrefix(v.Release.ID, core.VersionSelectorPrefix)
	var parts []string
	if v.Auto {
		parts = append(parts, word(extend.T("Auto").Source))
	}
	if resolutionSuffix == "4k" && showReadiness {
		parts = append(parts, "2160p")
	} else if resolutionSuffix == "" {
		height := versionMenuHeight(v)
		if showReadiness && v.Info.Estimated && info.Height > 0 {
			height = info.ResolutionTier()
		}
		if height > 0 {
			if height == 2160 && showReadiness {
				parts = append(parts, "2160p")
			} else {
				parts = append(parts, core.ResolutionLabel(0, height))
			}
		}
	}
	if v.MenuEdition != "" {
		parts = append(parts, v.MenuEdition)
	}
	if lang := core.VersionSlotLanguage(v.ID); lang != "" {
		if name := releaseparse.LanguageDisplayName(lang); name != "" {
			parts = append(parts, name)
		}
	}
	if layout := StereoLayout(v.Release, v.Info); layout != "" {
		parts = append(parts, layout)
	}

	required := len(parts)
	const budget = 28
	join := func(parts []string, separator string) string {
		label := strings.Join(parts, separator)
		if readiness == "" {
			return label
		}
		if label == "" {
			return readiness
		}
		return label + separator + readiness
	}
	separator := " · "
	add := func(part string) {
		if part == "" {
			return
		}
		candidate := append(parts, part)
		if showReadiness || utf8.RuneCountInString(join(candidate, separator)) <= budget || len(parts) == 0 {
			parts = candidate
		} else if utf8.RuneCountInString(join(candidate, "·")) <= budget {
			separator, parts = "·", candidate
		}
	}
	alt, slotSource := core.VersionSlotPickerFacts(v.ID)
	source := core.SourceLabel(info.Source)
	if placeholder {
		switch slotSource {
		case "remux":
			source = "Remux"
		case "disc":
			source = "Blu-ray"
		case "web":
			source = "WEB-DL"
		default:
			source = ""
		}
	}
	switch source {
	case "Blu-ray":
		source = word(extend.T("BluRay").Source)
	case "WEB-DL", "WEBRip":
		source = word(extend.T("WEB").Source)
	}
	add(source)
	if !placeholder {
		add(VersionAudioLabel(info))
		if size := VersionPayloadSize(v.Release.Size, v.Info); size > 0 && (showReadiness || !v.Auto) {
			gb := strconv.FormatFloat(float64(size)/(1<<30), 'f', 1, 64)
			if gb == "0.0" {
				add(VersionSizeLabel(size))
			} else {
				format := extend.T("{size} GB").Source
				add(rowtext.Template(format, "size", gb).Render(locale, strings.ReplaceAll(format, "{size}", gb)))
			}
		}
	}
	if alt && (placeholder || source == "" && VersionAudioLabel(info) == "") {
		add(word(extend.T("Alt").Source))
	}
	if !showReadiness && versionReady(v) && !v.Auto {
		add(word(extend.T("Ready").Source))
	} else if !showReadiness && v.Availability == core.VersionFetch && !placeholder {
		add(word(extend.T("Needs download").Source))
	}
	if len(parts) == 0 {
		parts = append(parts, word(extend.T("Version").Source))
	}

	label := join(parts, separator)
	key := func(label string) string { return resolutionSuffix + "\x00" + label }
	for n := 2; used[key(label)]; n++ {
		suffix := " · " + strconv.Itoa(n)
		for !showReadiness && len(parts) > max(1, required) && utf8.RuneCountInString(join(parts, separator)+suffix) > budget {
			parts = parts[:len(parts)-1]
		}
		label = join(parts, separator) + suffix
	}
	used[key(label)] = true
	return label
}
