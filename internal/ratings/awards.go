package ratings

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// Awards a rating provider's answer can name.
const (
	AwardOscarWinner  = "oscar_winner"
	AwardEmmyWinner   = "emmy_winner"
	AwardGlobeWinner  = "globe_winner"
	AwardOscarNominee = "oscar_nominee"
	AwardEmmyNominee  = "emmy_nominee"
	AwardGlobeNominee = "globe_nominee"
)

// omdbAwards matches how OMDb opens its line on the title's leading award:
// "Won 6 Oscars. 175 wins & ...", "Nominated for 8 Primetime Emmys. ...".
var omdbAwards = regexp.MustCompile(`(?i)\b(won|nominated for) \d+ (oscar|primetime emmy|golden globe)s?\b`)

func omdbAward(data []byte) string {
	var response struct{ Awards string }
	if json.Unmarshal(data, &response) != nil {
		return ""
	}
	m := omdbAwards.FindStringSubmatch(response.Awards)
	if m == nil {
		return ""
	}
	name := map[string]string{"oscar": "oscar", "primetime emmy": "emmy", "golden globe": "globe"}[strings.ToLower(m[2])]
	if strings.EqualFold(m[1], "won") {
		return name + "_winner"
	}
	return name + "_nominee"
}

// mdblistAward reads MDBList's keywords for the Oscars. It has none for the
// Emmys or the Golden Globes.
func mdblistAward(data []byte) string {
	var response struct {
		Keywords []json.RawMessage `json:"keywords"`
	}
	if json.Unmarshal(data, &response) != nil {
		return ""
	}
	award := ""
	for _, name := range mdblistKeywords(response.Keywords) {
		if name == "best-picture-winner" {
			return AwardOscarWinner
		}
		if strings.HasPrefix(name, "best-picture-nom") {
			award = AwardOscarNominee
		}
	}
	return award
}

func awardSource(cfg Settings, title *core.Title) (string, string) {
	for _, provider := range [...]string{"omdb", "mdblist"} {
		if !eligible(title, provider) {
			continue
		}
		switch {
		case cfg.Provider == provider && cfg.APIKey != "":
			return provider, cfg.APIKey
		case cfg.BackupProvider == provider && cfg.BackupAPIKey != "":
			return provider, cfg.BackupAPIKey
		}
	}
	return "", ""
}

// NeedsPosterAward uses the existing page snapshot, including checked misses.
func (s *Service) NeedsPosterAward(ctx context.Context, title *core.Title) bool {
	page, _ := ctx.Value(pageSnapshotKey{s}).(pageSnapshot)
	row, checked := page.rows[title.Key]
	if !checked || row.awardsChecked(sourceOf(title)) {
		return false
	}
	cfg, err := s.settings(ctx)
	if err != nil || !cfg.Enabled || page.provider != cacheProvider(cfg) {
		return false
	}
	provider, _ := awardSource(cfg, title)
	return provider != ""
}

// Awards returns the leading award of each title whose ratings are cached. It
// asks no provider.
func (s *Service) Awards(ctx context.Context, titles []core.Title) map[core.RatingKey]string {
	if s == nil || s.db == nil || len(titles) == 0 {
		return nil
	}
	ctx = s.WithPage(ctx, titles)
	cfg, err := s.settings(ctx)
	if err != nil || !cfg.Enabled {
		return nil
	}
	page, _ := ctx.Value(pageSnapshotKey{s}).(pageSnapshot)
	out := map[core.RatingKey]string{}
	for i := range titles {
		row := page.rows[titles[i].Key]
		if row.entry.Award != "" && row.servable(cfg, sourceOf(&titles[i]), s.o.Now()) {
			out[titles[i].Key] = row.entry.Award
		}
	}
	return out
}
