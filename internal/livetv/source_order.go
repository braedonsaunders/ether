package livetv

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/go-chi/chi/v5"
)

func init() {
	store.Register("livetv_source_order", 1, `CREATE TABLE livetv_source_order(source_id TEXT NOT NULL,group_name TEXT NOT NULL,owner_group TEXT NOT NULL,preference TEXT NOT NULL,PRIMARY KEY(source_id,group_name,owner_group));`)
}

type groupOrders struct {
	choices map[tidyGroup]string
	owners  []ownerOrder
}
type ownerOrder struct {
	group *compiledOwnerGroup
	id    string
}

// Compile on lineup changes. Tuning never reads the settings table.
func (s *Service) loadOrders(ctx context.Context, ordered bool) error {
	s.orderMu.Lock()
	defer s.orderMu.Unlock()
	if current := s.orders.Load(); !ordered && (current == nil || len(current.choices) == 0) {
		if current == nil {
			s.orders.Store(&groupOrders{})
		}
		return nil
	}
	rows, err := s.o.DB.QueryContext(ctx, "SELECT source_id,group_name,owner_group,preference FROM livetv_source_order")
	if err != nil {
		return err
	}
	defer rows.Close()
	o := &groupOrders{choices: map[tidyGroup]string{}}
	hasOwners := false
	for rows.Next() {
		var g tidyGroup
		var pref string
		if err := rows.Scan(&g.SourceID, &g.Group, &g.OwnerGroupID, &pref); err != nil {
			return err
		}
		o.choices[g] = pref
		hasOwners = hasOwners || g.OwnerGroupID != ""
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if hasOwners {
		if err := o.compile(ctx, s); err != nil {
			return err
		}
	}
	s.orders.Store(o)
	return nil
}

func (o *groupOrders) compile(ctx context.Context, s *Service) error {
	groups, err := s.OwnerGroups(ctx)
	if err != nil {
		return err
	}
	names, err := s.sourceNamesMap(ctx)
	if err != nil {
		return err
	}
	for _, g := range groups {
		if o.choices[tidyGroup{OwnerGroupID: g.ID}] == "" {
			continue
		}
		cg, err := compileSingleOwnerGroup(g, names)
		if err != nil {
			return err
		}
		o.owners = append(o.owners, ownerOrder{cg, g.ID})
	}
	return nil
}

func (o *groupOrders) preference(c Channel) string {
	if o == nil {
		return ""
	}
	// The first matching custom group with an override precedes the provider.
	for _, g := range o.owners {
		if pref := o.choices[tidyGroup{OwnerGroupID: g.id}]; pref != "" && g.group.matchesChannel(c) {
			return pref
		}
	}
	return o.choices[tidyGroup{SourceID: c.SourceID, Group: c.Group}]
}

func (s *Service) saveOrder(ctx context.Context, g tidyGroup, pref string) error {
	// Leave headroom for the PostgreSQL B-tree tuple header on transfer.
	if len(g.SourceID)+len(g.Group)+len(g.OwnerGroupID) > 2000 {
		return errors.New("source order group key too long")
	}
	if pref != "automatic" && pref != "motion" && pref != "resolution" {
		return errors.New("invalid source order")
	}
	tx, err := s.beginOwnerGroupWrite(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var exists bool
	if g.OwnerGroupID != "" {
		groups, err := readOwnerGroups(tx.QueryRowContext(ctx, "SELECT data FROM livetv_owner_groups WHERE id=1"))
		if err != nil {
			return err
		}
		exists = slices.ContainsFunc(groups, func(o OwnerGroup) bool { return o.ID == g.OwnerGroupID })
	} else if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM livetv_sources WHERE id=?)", g.SourceID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return ErrChannelChanged
	}
	if pref == "automatic" {
		_, err = tx.ExecContext(ctx, "DELETE FROM livetv_source_order WHERE source_id=? AND group_name=? AND owner_group=?", g.SourceID, g.Group, g.OwnerGroupID)
	} else {
		_, err = tx.ExecContext(ctx, `INSERT INTO livetv_source_order(source_id,group_name,owner_group,preference) VALUES(?,?,?,?) ON CONFLICT(source_id,group_name,owner_group) DO UPDATE SET preference=excluded.preference`, g.SourceID, g.Group, g.OwnerGroupID, pref)
	}
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE livetv_channel_epoch SET generation=generation+1 WHERE id=1"); err != nil {
		return err
	}
	if err = tx.Commit(); err == nil {
		s.bumpLineup()
		if cmp.Or(s.orders.Load().choices[g], "automatic") != pref {
			return ErrChannelChanged
		}
	}
	return err
}

type orderExample struct {
	Channel string  `json:"channel"`
	Input   string  `json:"input"`
	Scan    string  `json:"scan,omitempty"`
	Height  int     `json:"height"`
	Rate    float64 `json:"rate"`
	Manual  bool    `json:"manual"`
}

func (s *Service) sourceOrderRoutes(r chi.Router) {
	r.Post("/source-order", func(w http.ResponseWriter, r *http.Request) {
		var d struct {
			Group      tidyGroup `json:"group"`
			Preference string    `json:"preference"`
		}
		if !ownerBody(w, r, &d) {
			return
		}
		g := d.Group
		if (g.SourceID == "") == (g.OwnerGroupID == "") || g.OwnerGroupID != "" && g.Group != "" {
			ownerResult(w, nil, errors.New("invalid group"))
			return
		}
		ctx := r.Context()
		if d.Preference != "" {
			ownerResult(w, true, s.saveOrder(ctx, g, d.Preference))
			return
		}
		examples, err := s.orderExamples(ctx, g)
		if err != nil {
			ownerResult(w, nil, err)
			return
		}
		ownerResult(w, map[string]any{"preference": cmp.Or(s.orders.Load().choices[g], "automatic"), "examples": examples}, nil)
	})
}

// Pick a real played channel for the preview. Never resolve an input or
// expose its address. Only fetch one channel from the lineup.
func (s *Service) orderExamples(ctx context.Context, g tidyGroup) (map[string]orderExample, error) {
	match, err := s.compileTidy(ctx, tidyPolicy{Groups: []tidyGroup{g}})
	if err != nil {
		return nil, err
	}
	played := map[string]int{}
	s.history.entries.Range(func(_, v any) bool {
		h := v.(*SourceHistory)
		if !h.LastPlayed.IsZero() {
			played[h.ChannelID]++
		}
		return true
	})
	if len(played) == 0 {
		return nil, nil
	}
	list, err := s.channelSummaries(ctx)
	if err != nil {
		return nil, err
	}
	var id string
	for _, row := range list {
		if row.Kind != "iptv" || !row.Enabled || row.MergedInto != "" || played[row.ID] == 0 {
			continue
		}
		if row.SourceID == g.SourceID && row.Group == g.Group && g.SourceID != "" || len(match.owners) > 0 && match.owners[0].matchesSummary(row) {
			id = row.ID
			if played[id] > 1 {
				break
			}
		}
	}
	if id == "" {
		return nil, nil
	}
	c, err := s.Channel(ctx, id)
	if err != nil {
		return nil, err
	}
	examples := map[string]orderExample{}
	// Include the proposed override when resolving overlapping groups.
	preview := &groupOrders{choices: maps.Clone(s.orders.Load().choices)}
	if preview.choices == nil {
		preview.choices = map[tidyGroup]string{}
	}
	preview.choices[g] = "motion"
	if err := preview.compile(ctx, s); err != nil {
		return nil, err
	}
	for _, pref := range []string{"automatic", "motion", "resolution"} {
		preview.choices[g] = pref
		if pref == "automatic" {
			delete(preview.choices, g)
		}
		effective := preview.preference(c)
		if inputs := s.rankInputs(c, effective, true); len(inputs) > 0 {
			src := inputs[0]
			m := measuredInput(s.autoBackupHistory(c.ID, src), s.clockNow())
			examples[pref] = orderExample{c.displayName(), src.Name, m.scan, m.height, m.rate, c.OwnerStreamSources || len(c.OwnerInputOrder) > 0}
		}
	}
	return examples, nil
}

type inputQuality struct {
	scan             string
	height, channels int
	rate             float64
}

func inputScan(v *core.StreamInfo) string {
	if v.Interlaced || v.ProbedInterlaced != nil && *v.ProbedInterlaced {
		return "i"
	}
	if v.ProbedInterlaced != nil || v.FieldOrder == "progressive" {
		return "p"
	}
	return ""
}

func measuredInput(h SourceHistory, now time.Time) inputQuality {
	f := h.TuneFacts
	if f == nil || h.LastPlayed.IsZero() || now.Sub(h.LastPlayed) >= tuneFactsLifetime || now.Sub(f.At) >= tuneFactsLifetime {
		return inputQuality{}
	}
	v := f.Info.Video()
	if v == nil {
		return inputQuality{}
	}
	m := inputQuality{height: v.Height, rate: v.FrameRate, scan: inputScan(v)}
	for _, a := range f.Info.Streams {
		if a.Type == "audio" && a.Codec != "" {
			m.channels = max(m.channels, a.Channels, 1)
		}
	}
	return m
}

func (q inputQuality) compare(b inputQuality, motion bool) int {
	if (q.channels > 0) != (b.channels > 0) {
		return cmp.Compare(b.channels, q.channels)
	}
	if motion && min(q.height, b.height) >= 720 {
		if d := cmp.Compare(b.rate, q.rate); d != 0 {
			return d
		}
	}
	return cmp.Or(cmp.Compare(b.height, q.height), cmp.Compare(b.rate, q.rate), cmp.Compare(b.channels, q.channels))
}
