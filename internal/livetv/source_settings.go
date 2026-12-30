package livetv

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// sourceSettings are the settings of a source that need nothing from its
// provider: how it plays and what it may use. How often it is read is not one
// of them: that also decides how much of the guide is kept.
type sourceSettings struct {
	PlaybackMode                                                  PlaybackMode
	VOD                                                           bool
	Priority                                                      int
	ActivityRefreshMinutes                                        int
	MaxConnections, TuneGapSeconds, SlotWaitSeconds, TunesPerHour int
}

func (src *Source) settings() sourceSettings {
	return sourceSettings{src.PlaybackMode, src.VOD, src.Priority, src.ActivityRefreshMinutes,
		src.MaxConnections, src.TuneGapSeconds, src.SlotWaitSeconds, src.TunesPerHour}
}

func (src *Source) setSettings(v sourceSettings) {
	src.PlaybackMode, src.VOD, src.Priority, src.ActivityRefreshMinutes = v.PlaybackMode, v.VOD, v.Priority, v.ActivityRefreshMinutes
	src.MaxConnections, src.TuneGapSeconds, src.SlotWaitSeconds, src.TunesPerHour = v.MaxConnections, v.TuneGapSeconds, v.SlotWaitSeconds, v.TunesPerHour
}

func (src *Source) validateSettings() error {
	if !src.PlaybackMode.valid() {
		return fmt.Errorf("invalid playback mode")
	}
	if src.RefreshHours < -1 || src.RefreshHours > 24*365 || src.ActivityRefreshMinutes < 0 || src.ActivityRefreshMinutes > 24*60 || (src.ActivityRefreshMinutes > 0 && src.ActivityRefreshMinutes < 30) {
		return fmt.Errorf("invalid source refresh interval")
	}
	if src.MaxConnections < 0 || src.MaxConnections > 100 || src.TuneGapSeconds > 60 || src.SlotWaitSeconds < 0 || src.SlotWaitSeconds > 10 || src.TunesPerHour < 0 || src.TunesPerHour > 10000 {
		return fmt.Errorf("connection limits must be between 0 and 100, the gap between streams at most 60 seconds, and streams per hour at most 10,000")
	}
	return nil
}

// saveSourceSettings saves an owner's edit at once when it changes only settings.
// They must not wait for a provider whose playlist or guide cannot be read, and
// not be lost with it. It is false for every other edit: those are imported.
func (s *Service) saveSourceSettings(ctx context.Context, src Source) (Source, bool, error) {
	if src.ID == "" || src.Disabled || src.validateSettings() != nil {
		return src, false, nil
	}
	old, err := s.storedSourceByID(ctx, src.ID)
	if err != nil || old.Disabled {
		return src, false, nil // the import tells the error
	}
	copyAuth(&src)
	if s.keepStoredUploads(ctx, &src) != nil || s.prepareSourceAuth(ctx, &src) != nil {
		return src, false, nil
	}
	if src.Priority == 0 {
		src.Priority = old.Priority
	}
	wanted := src.settings()
	if wanted == old.settings() || !sameSourceInput(src, old) {
		return src, false, nil
	}

	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		return old, false, err
	}
	defer tx.Rollback()
	if err = s.lockChannelWriter(ctx, tx); err != nil {
		return old, false, err
	}
	if err = s.lockSourceEdits(ctx, tx, []string{src.ID}); err != nil {
		return old, false, err
	}
	current, err := s.sourceTx(ctx, tx, src.ID)
	if err != nil {
		return old, false, err
	}
	current.setSettings(wanted)
	vodTurnedOn, vodChanged, err := s.invalidateVODConnection(ctx, tx, current)
	if err != nil {
		return old, false, err
	}
	sealed, err := s.sealSource(storedSource(current))
	if err != nil {
		return old, false, err
	}
	// A save says nothing about the provider: its failure and the wait after it stay.
	sealed.LastError, sealed.LastErrorAt, sealed.RefreshFailures = current.LastError, current.LastErrorAt, current.RefreshFailures
	b, err := json.Marshal(sealed)
	if err != nil {
		return old, false, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE livetv_sources SET data=? WHERE id=?`, b, src.ID); err != nil {
		return old, false, err
	}
	if err = tx.Commit(); err != nil {
		return old, false, err
	}
	s.forgetSourceAuth(src.ID)
	s.wakeSourceRefresh()
	s.notifySourcesChanged()
	if vodChanged && s.o.VODSourceChanged != nil {
		s.o.VODSourceChanged(src.ID, vodTurnedOn)
	}
	s.o.Logger.Info("Live TV source settings saved", "sourceId", src.ID, "source", current.Name)
	all, err := s.Sources(ctx)
	if err != nil {
		return current, true, err
	}
	for _, v := range all {
		if v.ID == src.ID {
			return v, true, nil
		}
	}
	return current, true, sql.ErrNoRows
}

func (s *Service) sourceTx(ctx context.Context, tx *sql.Tx, id string) (Source, error) {
	var raw []byte
	if err := tx.QueryRowContext(ctx, `SELECT data FROM livetv_sources WHERE id=?`, id).Scan(&raw); err != nil {
		return Source{}, err
	}
	src, _, err := s.decodeSource(raw)
	return src, err
}

// sameSourceInput reports whether two sources read the same things in the same
// way. What an import reports about the provider does not count.
func sameSourceInput(a, b Source) bool {
	input := func(src Source) []byte {
		src = storedSource(src)
		src.setSettings(sourceSettings{})
		src.UpdatedAt, src.LoginPool, src.Account, src.Groups = time.Time{}, false, nil, nil
		src.ArchiveTimezone, src.SkippedVOD, src.KeptChannels, src.KeptChannelCount = "", 0, nil, 0
		src.PlaylistGuide, src.PlaybackCDNDomains, src.VODStatus, src.AutoAddGuideTabs = false, nil, nil, false
		src.PlexCursor, src.PlexDisabledCursor, src.PlexGridRetries = 0, 0, nil
		copyAuth(&src)
		for i := range src.Logins {
			src.Logins[i].Account, src.Logins[i].Error, src.Logins[i].Label = nil, "", ""
		}
		out, _ := json.Marshal(src)
		return out
	}
	return bytes.Equal(input(a), input(b))
}

// errSourceDeleted ends the refresh of a source that was deleted meanwhile. Storing what
// it read would bring the source back.
var errSourceDeleted = fmt.Errorf("the source was deleted while it was read: %w", core.ErrNotFound)

// overtaken reports a refresh that ended because its source is no longer its own. That
// says nothing about the provider.
func overtaken(err error) bool {
	return errors.Is(err, errSourceBusy) || errors.Is(err, errSourceDeleted)
}

// keepNewerSettings gives src the settings that were saved while it was read
// from its provider (src.read is what they were when the reading began).
func (s *Service) keepNewerSettings(ctx context.Context, tx *sql.Tx, src *Source) error {
	if src.read == nil {
		return nil
	}
	stored, err := s.sourceTx(ctx, tx, src.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return errSourceDeleted
	}
	if err != nil {
		return err
	}
	was, now, v := *src.read, stored.settings(), src.settings()
	keepNewer(&v.PlaybackMode, was.PlaybackMode, now.PlaybackMode)
	keepNewer(&v.VOD, was.VOD, now.VOD)
	keepNewer(&v.Priority, was.Priority, now.Priority)
	keepNewer(&v.ActivityRefreshMinutes, was.ActivityRefreshMinutes, now.ActivityRefreshMinutes)
	keepNewer(&v.MaxConnections, was.MaxConnections, now.MaxConnections)
	keepNewer(&v.TuneGapSeconds, was.TuneGapSeconds, now.TuneGapSeconds)
	keepNewer(&v.SlotWaitSeconds, was.SlotWaitSeconds, now.SlotWaitSeconds)
	keepNewer(&v.TunesPerHour, was.TunesPerHour, now.TunesPerHour)
	src.setSettings(v)
	return nil
}

func keepNewer[T comparable](v *T, was, now T) {
	if now != was {
		*v = now
	}
}

// keepStoredPort keeps the stored spelling of an address that differs only in
// its default port. The console leaves :80 and :443 out, and that is no new
// address to send credentials to.
func keepStoredPort(src *Source, old Source) {
	if src.Auth != nil && old.Auth != nil && withoutDefaultPort(src.Auth.Server) == withoutDefaultPort(old.Auth.Server) {
		src.Auth.Server = old.Auth.Server
	}
}

func withoutDefaultPort(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return raw
	}
	u.Scheme, u.Host = strings.ToLower(u.Scheme), strings.ToLower(u.Host)
	if p := u.Port(); u.Scheme == "http" && p == "80" || u.Scheme == "https" && p == "443" {
		u.Host = strings.TrimSuffix(u.Host, ":"+p)
	}
	return u.String()
}
