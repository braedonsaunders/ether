package livetv

import (
	"context"
	"database/sql"
	"maps"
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
// the database itself: others can take what runs out while it does. A question names
// the places of that moment, so it adds to what was promised before and takes nothing
// back.
func (s *Service) PromisePlaces(node string, holders []string) {
	now := time.Now()
	s.loginPool.mu.Lock()
	defer s.loginPool.mu.Unlock()
	if s.loginPool.promised == nil {
		s.loginPool.promised = map[string]time.Time{}
	}
	for holder, until := range s.loginPool.promised {
		if !now.Before(until) {
			delete(s.loginPool.promised, holder)
		}
	}
	for _, holder := range holders {
		if holderNode(holder) == node {
			s.loginPool.promised[holder] = now.Add(LoginPlaceFor)
		}
	}
}

// PlacesPromised tells that every other server promised these places when it was asked
// at asked.
func (s *Service) PlacesPromised(asked time.Time, holders []string) {
	s.keepPromised(holders, asked.Add(LoginPlaceFor))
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
	_, err = s.extendPlaces(ctx, s.o.DB, shown, LoginPlaceFor)
	return err
}

// renewPromised writes down the places promised to other servers in the transaction
// of a new claim, which would count them as free.
func (s *Service) renewPromised(ctx context.Context, tx *sql.Tx, source, login string) error {
	s.loginPool.mu.Lock()
	promised := maps.Clone(s.loginPool.promised)
	s.loginPool.mu.Unlock()
	for holder, until := range promised {
		left := time.Until(until)
		if left <= 0 || jobGeneration(holder) != "" {
			continue
		}
		end, at := s.placeEnd(left)
		if _, err := tx.ExecContext(ctx, `UPDATE livetv_login_slots SET until_ms=`+end+` WHERE source_id=? AND login_id=? AND holder=?`,
			at, source, login, holder); err != nil {
			return err
		}
	}
	return nil
}
