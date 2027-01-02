package livetv

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/braedonsaunders/ether/internal/store"
	"github.com/go-chi/chi/v5"
)

type tidyDraft struct {
	tidyPolicy
	Offset    int  `json:"offset"`
	Limit     int  `json:"limit"`
	Originals bool `json:"originals"`
}
type tidyRow struct {
	StartsAt int64  `json:"startsAt,omitempty"`
	ID       string `json:"id"`
	Number   string `json:"number"`
	Name     string `json:"name"`
	NextName string `json:"nextName"`
	Hidden   bool   `json:"hidden,omitempty"`
	// BackupFor is the channel number the game is listed under.
	BackupFor string `json:"backupFor,omitempty"`
}
type tidyResult struct {
	Rows    []tidyRow `json:"rows"`
	Total   int       `json:"total"`
	Changed int       `json:"changed"`
}

func (s *Service) tidyRoutes(r chi.Router) {
	s.sourceOrderRoutes(r)
	r.Get("/tidy", func(w http.ResponseWriter, r *http.Request) {
		p, err := readTidyPolicy(r.Context(), s.o.DB)
		if err == nil && r.URL.Query().Has("all") {
			groups, e := s.tidyGroups(r.Context())
			err = e
			if r.URL.Query().Has("events") {
				p.Schedule = groups
			} else {
				p.Groups = groups
			}
		}
		ownerResult(w, p, err)
	})
	for _, action := range []string{"preview", "apply"} {
		r.Post("/tidy/"+action, func(w http.ResponseWriter, r *http.Request) {
			var draft tidyDraft
			if !ownerBody(w, r, &draft) {
				return
			}
			result, err := s.tidyChannels(r.Context(), draft, action == "apply")
			ownerResult(w, result, err)
		})
	}
}

func (s *Service) tidyGroups(ctx context.Context) ([]tidyGroup, error) {
	owners, err := s.OwnerGroups(ctx)
	if err != nil {
		return nil, err
	}
	list, err := s.channelSummaries(ctx)
	if err != nil {
		return nil, err
	}
	var groups []tidyGroup
	for _, g := range owners {
		groups = append(groups, tidyGroup{OwnerGroupID: g.ID})
	}
	seen := map[tidyGroup]bool{}
	for i := range list {
		c := &list[i]
		g := tidyGroup{SourceID: c.SourceID, Group: c.Group}
		if c.Kind == "iptv" && c.SourceID != "" && c.MergedInto == "" && !seen[g] {
			groups = append(groups, g)
			seen[g] = true
		}
	}
	return groups, nil
}

// Only a competing rule edit conflicts. The lineup can change between
// requests, so Apply counts again before taking the short writer lock.
func (s *Service) tidyChannels(ctx context.Context, d tidyDraft, save bool) (result tidyResult, err error) {
	if d.Limit == 0 {
		d.Limit = 100
	}
	if d.Offset < 0 || d.Limit < 1 || d.Limit > channelPageMax || len(d.Keep) > 200000 || len(d.Groups) > 200000 {
		return result, errors.New("invalid channel selection")
	}
	if len(d.Schedule) > 200000 || d.EventLead < 0 || d.EventLead > 24*60 || d.EventStay < 0 || d.EventStay > 12*60 {
		return result, errors.New("invalid schedule")
	}
	for _, g := range append(d.Groups[:len(d.Groups):len(d.Groups)], d.Schedule...) {
		if (g.OwnerGroupID == "") == (g.SourceID == "") {
			return result, errors.New("invalid channel group")
		}
	}
	current, err := readTidyPolicy(ctx, s.o.DB)
	if err != nil {
		return result, err
	}
	if current.Revision != d.Revision {
		return result, ErrChannelChanged
	}
	d.ScheduleSince = current.ScheduleSince
	if len(d.Schedule) == 0 {
		d.ScheduleSince = 0
	} else if d.ScheduleSince == 0 {
		d.ScheduleSince = s.o.Now().Unix()
	}
	var start int64
	if save {
		start, err = tidyGeneration(ctx, s.o.DB)
		if err != nil {
			return result, err
		}
	}
	list, err := s.channelSummaries(ctx)
	if err != nil {
		return result, err
	}
	next, err := s.projectLabels(ctx, list, d.tidyPolicy)
	if err != nil {
		return result, err
	}
	var events map[string]*ChannelTidy
	if len(d.Schedule)+len(current.Schedule) > 0 {
		events, err = s.previewSlots(ctx, list, next)
		if err != nil {
			return result, err
		}
	}
	result = reviewLabels(list, next, d, save, events)
	if !save {
		return result, nil
	}
	revision := d.Revision
	d.Revision = randomID()
	data, err := json.Marshal(d.tidyPolicy)
	if err != nil {
		return result, err
	}
	tx, err := s.beginOwnerGroupWrite(ctx)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	current, err = readTidyPolicy(ctx, tx)
	if err != nil {
		return result, err
	}
	if current.Revision != revision {
		return result, ErrChannelChanged
	}
	// The singleton key doubles as an active flag. At zero the editor still
	// sees the revision and any keeps, but lineup reads skip the rule.
	active := 0
	if len(d.Groups)+len(d.Schedule) != 0 {
		active = 1
	}
	if current.Revision == "" {
		_, err = tx.ExecContext(ctx, "INSERT INTO livetv_cleanup_rules(id,data) VALUES(?,?)", active, string(data))
	} else {
		_, err = tx.ExecContext(ctx, "UPDATE livetv_cleanup_rules SET id=?,data=?", active, string(data))
	}
	if err != nil {
		return result, err
	}
	if err = tx.QueryRowContext(ctx, "UPDATE livetv_channel_epoch SET generation=generation+1 WHERE id=1 RETURNING generation").Scan(&next.generation); err != nil {
		return result, err
	}
	if err = tx.Commit(); err == nil {
		// Reuse only a projection built from the exact preceding lineup.
		if next.generation == start+1 {
			s.lineupMu.Lock()
			if s.lineupRev <= start {
				if active == 0 {
					next = nil
				}
				s.tidyIndex.Store(next)
			}
			s.lineupMu.Unlock()
		}
		s.bumpLineup()
	}
	return result, err
}

func tidyGeneration(ctx context.Context, q store.Querier) (int64, error) {
	var gen int64
	err := q.QueryRowContext(ctx, "SELECT generation FROM livetv_channel_epoch WHERE id=1").Scan(&gen)
	return gen, err
}

func reviewLabels(list []ChannelSummary, next *tidyLookup, d tidyDraft, save bool, events map[string]*ChannelTidy) (result tidyResult) {
	for i := range list {
		c := &list[i]
		name := rawSummary(*c).Name
		flags := next.byID[c.ID]
		if event := events[c.ID]; event != nil {
			if emptySlot(flags) {
				flags = event
			}
			if emptySlot(c.Tidy) {
				copy := *c
				copy.Tidy = event
				if automaticName(event) {
					copy.Name = event.DisplayName
				}
				c = &copy
			}
		}
		if automaticName(flags) {
			name = flags.DisplayName
		}
		hidden := flags != nil && (flags.Heading || flags.Event != nil && flags.Event.Empty)
		var startsAt int64
		if flags != nil && flags.Event != nil && !flags.Event.Empty {
			startsAt = flags.Event.Start.UnixMilli()
		}
		wasTimed := c.Tidy != nil && c.Tidy.Event != nil && !c.Tidy.Event.Empty
		changed := wasTimed != (startsAt != 0) || c.Name != name || (c.Tidy != nil && (c.Tidy.Heading || c.Tidy.Event != nil && c.Tidy.Event.Empty)) != hidden
		if changed {
			result.Changed++
		}
		if save || (!d.Originals && !changed) || (d.Originals && (flags == nil || !flags.KeepOriginal)) {
			continue
		}
		if result.Total >= d.Offset && len(result.Rows) < d.Limit {
			row := tidyRow{StartsAt: startsAt, ID: c.ID, Number: c.Number, Name: c.Name, NextName: name, Hidden: hidden}
			if flags != nil && flags.Event != nil {
				row.BackupFor = flags.Event.BackupFor
			}
			result.Rows = append(result.Rows, row)
		}
		result.Total++
	}
	return result
}
