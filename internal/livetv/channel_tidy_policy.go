package livetv

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("livetv_cleanup", 1, `CREATE TABLE livetv_cleanup_rules(id INTEGER PRIMARY KEY,data TEXT NOT NULL);`)
}

type tidyGroup struct {
	OwnerGroupID string `json:"ownerGroupId,omitempty"`
	SourceID     string `json:"sourceId,omitempty"`
	Group        string `json:"group,omitempty"`
}

// All is expanded by the editor. A kept ID wins in every group.
type tidyPolicy struct {
	Schedule      []tidyGroup `json:"schedule,omitempty"`
	ScheduleSince int64       `json:"scheduleSince,omitempty"`
	// How long, in minutes, a game channel is listed before its start and
	// after its end, for every group with the schedule on. 0 is one hour.
	EventLead int             `json:"eventLead,omitempty"`
	EventStay int             `json:"eventStay,omitempty"`
	Groups    []tidyGroup     `json:"groups"`
	Keep      map[string]bool `json:"keep"`
	Revision  string          `json:"revision"`
}

func readTidyPolicy(ctx context.Context, q store.Querier) (p tidyPolicy, err error) {
	var data []byte
	err = q.QueryRowContext(ctx, "SELECT data FROM livetv_cleanup_rules").Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return p, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &p)
	}
	return
}

type tidyMatcher struct {
	providers map[tidyGroup]bool
	owners    []*compiledOwnerGroup
	keep      map[string]bool
}

func (s *Service) compileTidy(ctx context.Context, p tidyPolicy) (tidyMatcher, error) {
	m := tidyMatcher{providers: map[tidyGroup]bool{}, keep: p.Keep}
	wanted := map[string]bool{}
	for _, g := range p.Groups {
		if g.OwnerGroupID != "" {
			wanted[g.OwnerGroupID] = true
		} else {
			m.providers[g] = true
		}
	}
	if len(wanted) > 0 {
		groups, err := s.OwnerGroups(ctx)
		if err != nil {
			return m, err
		}
		names, err := s.sourceNamesMap(ctx)
		if err != nil {
			return m, err
		}
		for _, g := range groups {
			if wanted[g.ID] {
				owner, err := compileSingleOwnerGroup(g, names)
				if err != nil {
					return m, err
				}
				m.owners = append(m.owners, owner)
			}
		}
	}
	return m, nil
}

func (m tidyMatcher) covers(t channelRuleTarget) bool {
	if m.providers[tidyGroup{SourceID: t.SourceID, Group: t.Group}] {
		return true
	}
	for _, g := range m.owners {
		if g.matchesTarget(t) {
			return true
		}
	}
	return false
}
