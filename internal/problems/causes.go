package problems

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

var subjectGroups = [][]string{
	{TypeProviderAuth, TypeProviderOutage, TypeProviderQuota, TypeDebridFailed, TypeProviderSaturated},
	{TypeLiveInputLost, TypeLiveInputStalled},
}

func subjectPriority(typ string) int {
	for _, types := range subjectGroups {
		for index, candidate := range types {
			if candidate == typ {
				return len(types) - index
			}
		}
	}
	return 0
}

func (s *Service) openSubjectProblem(ctx context.Context, tx *sql.Tx, o Occurrence) (*record, error) {
	for _, types := range subjectGroups {
		if !slices.Contains(types, o.Type) {
			continue
		}
		for _, typ := range types {
			r, err := scanRecord(tx.QueryRowContext(ctx, `SELECT `+recordColumns+` FROM problems WHERE type=? AND subject_id=? AND status=? ORDER BY last_seen DESC LIMIT 1`, typ, o.Subject.ID, StatusOpen))
			if !errors.Is(err, sql.ErrNoRows) {
				return r, err
			}
		}
	}
	return nil, nil
}

func (s *Service) reportPlayFailure(ctx context.Context, p payload, play Occurrence) {
	if subject, typ, ok := s.playSource(ctx, p); ok {
		play.Subject, play.Type = subject, typ
		s.Report(ctx, play)
		return
	}
	code := p.str("reasonCode")
	var scope, name string
	switch code {
	case "video_conversion_off", "no_sources":
	case "release_unavailable":
		scope = p.str("qualityProfile")
		if scope == "" {
			return
		}
		code = "quality_profile"
		name = scope
	case "required_audio_missing":
		scope = p.str("reason")
	case "pinned_release_failed", "version_unavailable", "no_matching_version", "release_identity_rejected", "unsupported_archive", "source_missing", "source_damaged":
		if play.Title == nil {
			return
		}
		scope, name = play.Title.Key, play.Title.Title
	case "provider_stream_limit", "download_service_busy", "download_limit", "download_refused", "provider_sign_in_failed", "search_paused", "indexer_budget_exhausted", "source_budget_exhausted":
		scope = p.str("indexer")
	default:
		return
	}
	digest := sha256.Sum256([]byte(scope))
	if play.Subject.ID == "" {
		play.Subject = Subject{Kind: "cause", ID: fmt.Sprintf("%s:%x", code, digest[:12]), Name: name}
	}
	play.Facts["cause"] = code
	play.Facts["profile"] = scope
	group := key(play.Type, play.Subject.ID)
	s.mu.Lock()
	previous, found := s.playFailures[group]
	if found && previous.attemptID == play.attemptID {
		s.mu.Unlock()
		return
	}
	if len(s.playFailures) >= maxPending {
		clear(s.playFailures)
	}
	s.playFailures[group] = play
	s.mu.Unlock()
	if !found || play.At.Sub(previous.At) >= time.Hour || play.At.Before(previous.At) {
		return
	}
	play.prior = &previous
	s.Report(ctx, play)
}

func (s *Service) ObserveSuccessfulPlay(ctx context.Context, device Ref, viewer *Ref, title *TitleRef, picturedAt time.Time) {
	if s == nil || s.db == nil || viewer == nil || title == nil || picturedAt.IsZero() {
		return
	}
	var candidates []Occurrence
	s.mu.Lock()
	for group, play := range s.playFailures {
		if play.Type == TypePlaybackNeverStarted && play.Title != nil && play.Viewer != nil && play.Device != nil && play.Device.ID == device.ID &&
			play.Title.Key == title.Key && play.Viewer.ID == viewer.ID && !play.At.After(picturedAt) {
			delete(s.playFailures, group)
			candidates = append(candidates, play)
		}
	}
	s.mu.Unlock()
	for _, play := range candidates {
		row := s.db.QueryRowContext(ctx, `SELECT `+recordColumns+` FROM problems WHERE type=? AND subject_id=? AND status=? ORDER BY last_seen DESC LIMIT 1`, play.Type, play.Subject.ID, StatusOpen)
		r, err := scanRecord(row)
		if err != nil || picturedAt.Before(r.LastSeen) || len(r.Affected.Devices) != 1 || len(r.Affected.Viewers) != 1 || len(r.Affected.Titles) != 1 {
			continue
		}
		if r.Affected.Devices[0].ID == device.ID && r.Affected.Viewers[0].ID == viewer.ID && r.Affected.Titles[0].Key == title.Key {
			s.recover(ctx, Recovery{r.Type, r.Subject.ID, "The same viewer started this title on the same device"}, picturedAt)
		}
	}
}

func (s *Service) playSource(ctx context.Context, p payload) (Subject, string, bool) {
	var types []string
	switch p.str("reasonCode") {
	case "search_paused", "indexer_budget_exhausted", "source_budget_exhausted":
		types = []string{TypeIndexerOutage, TypeIndexerBudget}
	case "provider_sign_in_failed", "download_service_busy", "downloads_paused", "download_limit", "download_refused", "source_unavailable", "timeout":
		types = []string{TypeProviderAuth, TypeProviderOutage, TypeProviderQuota, TypeDebridFailed}
	}
	for _, typ := range types {
		rows, err := s.db.QueryContext(ctx, `SELECT subject_kind, subject_id, subject_name FROM problems WHERE type=? AND status=? ORDER BY last_seen DESC LIMIT 50`, typ, StatusOpen)
		if err != nil {
			continue
		}
		var match Subject
		for rows.Next() {
			var subject Subject
			if rows.Scan(&subject.Kind, &subject.ID, &subject.Name) != nil {
				continue
			}
			if strings.EqualFold(p.str("indexer"), subject.ID) || strings.EqualFold(p.str("indexer"), subject.Name) ||
				strings.HasPrefix(strings.ToLower(p.str("reason")), strings.ToLower(subject.Name)+" ") {
				match = subject
				break
			}
		}
		rows.Close()
		if match.ID != "" {
			return match, typ, true
		}
	}
	return Subject{}, "", false
}
