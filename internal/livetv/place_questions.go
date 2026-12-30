package livetv

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"time"
)

// The place of a stream at its provider is kept in the database, for LoginPlaceFor at
// a time. A server that can't reach the database asks the others to promise it its
// places (PromisePlaces). While none of them reaches it either, each gives none of
// these to a stream of its own for the time asked for, and the streams go on.
//
// A place that has run out all the same is taken only after its server was asked
// whether it still shows it (askHolders).

// placePromise is what one server was promised. It holds for these places only, and
// the next question of that server replaces it.
type placePromise struct {
	holders []string
	until   time.Time
}

// newHolder names the stream a place is for, and the server that shows it.
func (s *Service) newHolder() string {
	if s.o.Node == "" {
		return randomID()
	}
	return s.o.Node + "." + randomID()
}

// holderNode is the server of a holder, empty for one of a server that doesn't ask.
func holderNode(holder string) string {
	node, _, ok := strings.Cut(holder, ".")
	if !ok {
		return ""
	}
	return node
}

// HeldPlaces are the places of the streams that run here.
func (s *Service) HeldPlaces() []string {
	s.loginPool.mu.Lock()
	defer s.loginPool.mu.Unlock()
	var out []string
	for _, l := range s.loginPool.live {
		if !l.lost.Load() {
			out = append(out, l.holder)
		}
	}
	return out
}

// ShownPlaces are those of the named places whose streams still run here.
func (s *Service) ShownPlaces(holders []string) []string {
	held := s.HeldPlaces()
	return slices.DeleteFunc(slices.Clone(holders), func(h string) bool { return !slices.Contains(held, h) })
}

// PromisePlaces promises another server its places. Only for a server that can't reach
// the database itself: others can take what runs out while it does.
func (s *Service) PromisePlaces(node string, holders []string) {
	asked := time.Now()
	s.loginPool.mu.Lock()
	defer s.loginPool.mu.Unlock()
	if s.loginPool.promised == nil {
		s.loginPool.promised = map[string]placePromise{}
	}
	s.loginPool.promised[node] = placePromise{holders: slices.Clone(holders), until: asked.Add(loginSlotFor)}
}

// renewHolders is renewLoginSlot for the streams of another server.
func (s *Service) renewHolders(ctx context.Context, holders []string, now time.Time) error {
	for _, holder := range holders {
		if _, err := s.o.DB.ExecContext(ctx, `UPDATE livetv_login_slots SET until_ms=? WHERE holder=?`, now.Add(loginSlotFor).UnixMilli(), holder); err != nil {
			return err
		}
	}
	return nil
}

// PlacesPromised tells that every other server promised these places when it was asked
// at asked.
func (s *Service) PlacesPromised(asked time.Time, holders []string) {
	s.loginPool.mu.Lock()
	defer s.loginPool.mu.Unlock()
	until := asked.Add(loginSlotFor)
	for _, l := range s.loginPool.live {
		if slices.Contains(holders, l.holder) && l.until.Before(until) {
			l.until = until
		}
	}
}

// askHolders asks the servers whose places at a sign-in have run out whether they
// still show them, each server once for a whole tune. Those they show are renewed
// for them. A server that doesn't answer has lost them.
func (s *Service) askHolders(ctx context.Context, source, login string, asked map[string]bool) error {
	if s.o.AskPlaces == nil || s.o.Node == "" {
		return nil
	}
	now := time.Now()
	rows, err := s.o.DB.QueryContext(ctx, `SELECT holder FROM livetv_login_slots WHERE source_id=? AND login_id=? AND until_ms<=?`, source, login, now.Add(time.Second).UnixMilli())
	if err != nil {
		return err
	}
	defer rows.Close()
	questions := map[string][]string{}
	for rows.Next() {
		var holder string
		if err := rows.Scan(&holder); err != nil {
			return err
		}
		if node := holderNode(holder); node != "" && node != s.o.Node && !asked[node] {
			questions[node] = append(questions[node], holder)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	if len(questions) == 0 {
		return nil
	}
	answers := make(chan []string, len(questions))
	for node, holders := range questions {
		asked[node] = true
		go func() { answers <- s.o.AskPlaces(ctx, node, holders) }()
	}
	var shown []string
	for range questions {
		shown = append(shown, <-answers...)
	}
	return s.renewHolders(ctx, shown, time.Now())
}

// renewPromised writes down the places promised to other servers in the transaction
// of a new claim, which would count them as free.
func (s *Service) renewPromised(ctx context.Context, tx *sql.Tx, source, login string, now time.Time) error {
	s.loginPool.mu.Lock()
	promised := map[string]time.Time{}
	for node, p := range s.loginPool.promised {
		if !now.Before(p.until) {
			delete(s.loginPool.promised, node)
			continue
		}
		for _, holder := range p.holders {
			promised[holder] = p.until
		}
	}
	s.loginPool.mu.Unlock()
	for holder, until := range promised {
		if _, err := tx.ExecContext(ctx, `UPDATE livetv_login_slots SET until_ms=? WHERE source_id=? AND login_id=? AND holder=? AND until_ms<?`,
			until.UnixMilli(), source, login, holder, until.UnixMilli()); err != nil {
			return err
		}
	}
	return nil
}
