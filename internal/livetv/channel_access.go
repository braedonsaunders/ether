package livetv

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("livetv", 12, `CREATE INDEX livetv_channels_enabled ON livetv_channels(id) WHERE json_extract(data,'$.enabled')=1;`)
	store.RegisterDialect("livetv", 12, store.Postgres, `CREATE INDEX livetv_channels_enabled ON livetv_channels(id) WHERE (data::jsonb->>'enabled')='true';`)
}

// Channel access has one source: each viewer's Policy. The owner edits it on
// the viewer's page (their allowed channels) and on each channel (which
// viewers may watch it); both write the same policies.

// Permits reports whether the policy lets its viewer watch channel id, which
// is private when only granted viewers may watch it. Rating and library
// limits are checked separately.
func (p Policy) Permits(id string, private bool) bool {
	if p.Disabled {
		return false
	}
	if !p.Restricted {
		return !private || slices.Contains(p.Granted, id)
	}
	if p.channelSet != nil {
		_, ok := p.channelSet[id]
		return ok
	}
	return slices.Contains(p.Channels, id)
}

// channelPermitted is the one channel access check for playback, lineups and
// guides: the viewer's policy, which the owner passes. A channel from a
// viewer's own source (Viewer set) belongs to that viewer alone: no grant
// shares it, a Kids account does not get it, and the owner sees it only on the console, never in apps.
func channelPermitted(u *core.User, pol Policy, c Channel) bool {
	if u == nil {
		return false
	}
	if c.Viewer != 0 {
		if u.IsOwner && u.ID == 0 {
			return true // the console's owner view
		}
		return u.ID == c.Viewer && !pol.Disabled && !pol.kid
	}
	return u.IsOwner || pol.Permits(c.ID, c.Private)
}

// normalize drops duplicates, the channel list of an unrestricted viewer (who
// sees every public channel) and the grants of a restricted one (whose list
// already names every channel they see).
func (p *Policy) normalize() {
	if p.Restricted {
		p.Channels = uniqueIDs(p.Channels)
		p.Granted = nil
		return
	}
	p.Channels = nil
	p.Granted = uniqueIDs(p.Granted)
}

func uniqueIDs(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	out := ids[:0]
	for _, id := range ids {
		if _, dup := seen[id]; id == "" || dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// indexChannels makes Permits constant time for long allow-lists: a guide
// checks every channel against the same policy.
func (p *Policy) indexChannels() {
	if len(p.Channels) < 16 {
		return
	}
	p.channelSet = make(map[string]struct{}, len(p.Channels))
	for _, id := range p.Channels {
		p.channelSet[id] = struct{}{}
	}
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func savePolicy(ctx context.Context, db execer, p Policy) error {
	p.normalize()
	p.channelSet = nil
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO livetv_policies(user_id,data) VALUES(?,?) ON CONFLICT(user_id) DO UPDATE SET data=excluded.data`, p.UserID, b)
	return err
}

func readPolicy(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, userID int64) (Policy, error) {
	p := Policy{UserID: userID}
	var b []byte
	err := db.QueryRowContext(ctx, `SELECT data FROM livetv_policies WHERE user_id=?`, userID).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return p, nil
	}
	if err == nil {
		err = json.Unmarshal(b, &p)
		p.UserID = userID
	}
	return p, err
}

// Policies lists every stored viewer policy. Viewers without one see every
// channel.
func (s *Service) Policies(ctx context.Context) ([]Policy, error) {
	rows, err := s.o.DB.QueryContext(ctx, `SELECT user_id, data FROM livetv_policies ORDER BY user_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Policy{}
	for rows.Next() {
		var id int64
		var b []byte
		if err := rows.Scan(&id, &b); err != nil {
			return nil, err
		}
		var p Policy
		if err := json.Unmarshal(b, &p); err != nil {
			return nil, err
		}
		p.UserID = id
		out = append(out, p)
	}
	return out, rows.Err()
}

// ChannelViewers changes which viewers may watch one channel by editing their
// policies. Allowing a restricted viewer adds the channel to their list;
// allowing an unrestricted one grants a private channel (a public one they
// already see). Denying a private channel removes it from the list or the
// grants. Denying a public channel to an unrestricted viewer restricts them to
// every other channel they can see now, so they stop receiving new channels
// automatically. A viewer with Live TV disabled keeps it disabled.
type ChannelViewers struct {
	Allow []int64 `json:"allow,omitempty"`
	Deny  []int64 `json:"deny,omitempty"`
}

func (s *Service) SetChannelViewers(ctx context.Context, channelID string, change ChannelViewers) error {
	for _, id := range append(slices.Clone(change.Allow), change.Deny...) {
		if id <= 0 {
			return fmt.Errorf("viewer ids must be positive")
		}
	}
	if slices.ContainsFunc(change.Allow, func(id int64) bool { return slices.Contains(change.Deny, id) }) {
		return fmt.Errorf("a viewer cannot be both allowed and denied")
	}
	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, store.DialectOf(s.o.DB), tx, "livetv_policies"); err != nil {
		return err
	}
	channels, err := channelAccess(ctx, tx)
	if err != nil {
		return err
	}
	private, found := channels[channelID]
	if !found {
		return core.ErrNotFound
	}
	for _, id := range change.Allow {
		p, err := readPolicy(ctx, tx, id)
		if err != nil {
			return err
		}
		// Live TV switched off stays off; the grant still applies when it is back.
		enabled := p
		enabled.Disabled = false
		switch {
		case enabled.Permits(channelID, private):
			continue
		case p.Restricted:
			p.Channels = append(p.Channels, channelID)
		default:
			p.Granted = append(p.Granted, channelID)
		}
		if err := savePolicy(ctx, tx, p); err != nil {
			return err
		}
	}
	for _, id := range change.Deny {
		p, err := readPolicy(ctx, tx, id)
		if err != nil {
			return err
		}
		drop := func(c string) bool { return c == channelID }
		switch {
		case p.Restricted:
			if !slices.Contains(p.Channels, channelID) {
				continue
			}
			p.Channels = slices.DeleteFunc(p.Channels, drop)
		case private:
			if !slices.Contains(p.Granted, channelID) {
				continue
			}
			p.Granted = slices.DeleteFunc(p.Granted, drop)
		default:
			// Everything they see today except this channel.
			seen := []string{}
			enabled := p
			enabled.Disabled = false
			for _, c := range sortedKeys(channels) {
				if c != channelID && enabled.Permits(c, channels[c]) {
					seen = append(seen, c)
				}
			}
			p.Restricted = true
			p.Channels = seen
		}
		if err := savePolicy(ctx, tx, p); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if err := s.refreshVirtualGuideIfWarm(ctx); err != nil {
		return err
	}
	s.wakePersonalLoop()
	s.bumpLineup()
	return nil
}

// channelAccess maps every channel id to whether it is private.
func channelAccess(ctx context.Context, db queryer) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, data FROM livetv_channels ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		var b []byte
		if err := rows.Scan(&id, &b); err != nil {
			return nil, err
		}
		var c struct {
			Private bool `json:"private"`
		}
		if err := json.Unmarshal(b, &c); err != nil {
			return nil, fmt.Errorf("live TV channel %s: %w", id, err)
		}
		out[id] = c.Private
	}
	return out, rows.Err()
}

func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// VisibleTo reports whether Live TV has an enabled channel this viewer can
// access. It checks existence in SQL when no group app rule hides the target
// surface, and otherwise uses the epoch-cached channel summary index.
func (s *Service) VisibleTo(ctx context.Context, u *core.User) bool {
	if !s.Enabled() {
		return false
	}
	if u == nil {
		return false
	}
	ctx, pol, err := s.withPolicy(ctx, u)
	if err != nil || pol.Disabled {
		return false
	}
	app := core.LiveApp(ctx)
	if slices.Contains(Apps, app) {
		if idx, err := s.cachedOwnerGroupIndex(ctx); err == nil && idx.hasAppHides(app) {
			summaries, err := s.channelSummaries(ctx)
			if err != nil {
				return false
			}
			for _, c := range summaries {
				if !c.Enabled || slices.Contains(c.HiddenApps, app) {
					continue
				}
				if s.sourcePaused(ctx, Channel{SourceID: c.SourceID, Viewer: c.Viewer}) {
					continue
				}
				if channelPermitted(u, pol, Channel{ID: c.ID, Private: c.Private, Viewer: c.Viewer}) {
					return true
				}
			}
			return false
		}
	}
	d := store.DialectOf(s.o.DB)
	trueValue := "1"
	if d == store.Postgres {
		trueValue = "'true'"
	}
	enabled := store.JSONText(d, "data", "enabled") + "=" + trueValue
	// A paused source's channels are not offered.
	sourceID := store.JSONText(d, "livetv_channels.data", "sourceId")
	enabled += " AND (" + sourceID + " IS NULL OR " + sourceID + " NOT IN (SELECT id FROM livetv_sources WHERE " + store.JSONText(d, "livetv_sources.data", "disabled") + "=" + trueValue + "))"
	if slices.Contains(Apps, app) {
		// Apps are fixed identifiers, so the literal is safe; the stored list
		// is a JSON array of them.
		hidden := store.JSONText(d, "data", "hiddenApps")
		enabled += " AND (" + hidden + " IS NULL OR " + hidden + ` NOT LIKE '%"` + app + `"%')`
	}
	exists := func(where string, args ...any) bool {
		var one int
		return s.o.DB.QueryRowContext(ctx, `SELECT 1 FROM livetv_channels WHERE `+where+` LIMIT 1`, args...).Scan(&one) == nil
	}
	// A viewer's own channels count for that viewer only.
	viewerCol := store.JSONInt(d, "data", "viewer")
	if u.ID > 0 && !pol.Disabled && !pol.kid && s.ViewerSourcesAllowed() && exists(enabled+" AND "+viewerCol+"=?", u.ID) {
		return true
	}
	enabled += " AND (" + viewerCol + " IS NULL OR " + viewerCol + "=0)"
	if u.IsOwner {
		return exists(enabled)
	}
	if !pol.Restricted {
		private := store.JSONText(d, "data", "private")
		if exists(enabled + " AND (" + private + " IS NULL OR " + private + "<>" + trueValue + ")") {
			return true
		}
	}
	ids := pol.Granted
	if pol.Restricted {
		ids = pol.Channels
	}
	for chunk := range slices.Chunk(ids, 400) {
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		if exists(enabled+" AND id IN ("+strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")+")", args...) {
			return true
		}
	}
	return false
}
