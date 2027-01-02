package livetv

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// An automatic backup is the picture of another channel. It has one access rule:
// a viewer gets it only where they may watch that channel itself. A new press,
// a recovery and catch-up all ask here.

type backupViewer struct {
	user core.User
	pin  channelPINGrant
}

// mayUseBackup reports whether v may be given the donor's picture for c between
// from and to. An error says that the rules could not be read.
func (s *Service) mayUseBackup(ctx context.Context, v backupViewer, c Channel, donorID string, from, to time.Time) (bool, error) {
	donor, err := s.Channel(ctx, donorID)
	if errors.Is(err, core.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// The PIN entered for c is the viewer's own: it opens the same lock on the donor.
	pin := v.pin
	if pin.channel == c.ID {
		pin.channel = donor.ID
	}
	ctx = context.WithValue(ctx, channelPINKey{}, pin)
	programmes, err := s.programmes(ctx, donor, from, to)
	if err != nil {
		return false, err
	}
	on := []*Programme{nil}
	if len(programmes) > 0 {
		on = on[:0]
		for i := range programmes {
			on = append(on, &programmes[i])
		}
	}
	for _, p := range on {
		if !s.allowed(ctx, &v.user, donor, p) {
			// A read that failed looks like a no.
			return false, s.o.DB.PingContext(ctx)
		}
	}
	return true, nil
}

// closedBackups lists the channels whose picture one of the viewers may not be
// given as a backup of c, in order. unknown is the answer for one whose rules
// could not be read.
func (s *Service) closedBackups(viewers []backupViewer, c Channel, from, to time.Time, unknown bool) []string {
	if len(viewers) == 0 || !hasAutoStreamSources(c) {
		return nil
	}
	base := s.serviceContext()
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithTimeout(base, 2*time.Second)
	defer cancel()
	var closed []string
	for _, src := range c.StreamSources {
		if src.AutoFrom == "" || slices.Contains(closed, src.AutoFrom) {
			continue
		}
		for _, v := range viewers {
			may, err := s.mayUseBackup(ctx, v, c, src.AutoFrom, from, to)
			if err != nil {
				may = !unknown
			}
			if !may {
				closed = append(closed, src.AutoFrom)
				break
			}
		}
	}
	slices.Sort(closed)
	return closed
}

// backupAudience names the backups of c that are closed to this viewer. Viewers
// for whom it differs never share a picture, so one who joins another's output
// can't be given what only the other may see.
func (s *Service) backupAudience(u *core.User, pin channelPINGrant, c Channel) string {
	now := s.o.Now()
	return strings.Join(s.closedBackups([]backupViewer{{*u, pin}}, c, now, now.Add(time.Second), true), ",")
}

// closedInputs lists the inputs of c that must not be opened now: what was
// closed at the press, and what has closed since to anyone watching this output.
// Where that can't be read, the answer given at the press stands.
func (s *Service) closedInputs(c Channel) []string {
	if !hasAutoStreamSources(c) {
		return nil
	}
	s.mu.Lock()
	sessions := make([]*session, 0, len(s.sessions))
	for _, ss := range s.sessions {
		sessions = append(sessions, ss)
	}
	s.mu.Unlock()
	var viewers []backupViewer
	for _, ss := range sessions {
		ss.mu.Lock()
		if !ss.closed && ss.catchUp == nil && ss.info.Channel.ID == c.ID && ss.info.Channel.audience == c.audience {
			viewers = append(viewers, backupViewer{ss.user, ss.channelPIN})
		}
		ss.mu.Unlock()
	}
	now := s.o.Now()
	closed := s.closedBackups(viewers, c, now, now.Add(time.Second), false)
	return inputsFrom(c, append(closed, strings.Split(c.audience, ",")...))
}

// inputsFrom lists the automatic inputs of c that come from these channels.
func inputsFrom(c Channel, donors []string) []string {
	var ids []string
	for _, src := range c.StreamSources {
		if src.AutoFrom != "" && slices.Contains(donors, src.AutoFrom) {
			ids = append(ids, src.ID)
		}
	}
	return ids
}
