package livetv

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/store"
	"modernc.org/sqlite"
)

// Jellyfin and Emby name a channel by an identity made from its ID. A beta kept an index
// over a function of Ether's for that. The version before has no such function: after going
// back it could neither write a channel nor make a backup, so the index is gone. The
// function stays for the database of a beta until its index has been dropped.
func init() {
	sqlite.MustRegisterDeterministicScalarFunction("ether_channel_guid", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		id, _ := args[0].(string)
		guid, _ := ids.StringGUID(ids.Channel, id)
		return guid, nil
	})
	store.Register("livetv_channel_guid", 1, "")
	// PostgreSQL keeps the function in the database: a beta server beside this one, or after
	// going back to it, asks with it. The beta's questions name no index, and are only
	// slower without it.
	store.RegisterDialect("livetv_channel_guid", 1, store.Postgres, `
		CREATE FUNCTION ether_channel_guid(text) RETURNS text LANGUAGE sql IMMUTABLE STRICT AS $$
			SELECT '`+channelGUIDPrefix+`' || substr(encode(sha256(convert_to($1,'UTF8')), 'hex'), 1, 16)
		$$;
	`)
	store.RegisterAfter("livetv_channel_guid", "livetv")
	store.Register("livetv_channel_guid", 2, "DROP INDEX IF EXISTS livetv_channel_guid;")
}

// channelGUIDs finds the enabled channels of one lineup by their identity. It is made when
// an app first asks, and again after the lineup has changed.
type channelGUIDs struct {
	lineup []ChannelSummary
	at     map[uint64]int32 // by the part of the identity that differs; -1 for more than one
}

// guidNumber is the part of a channel's identity that differs from another channel's.
func guidNumber(guid string) (uint64, bool) {
	if len(guid) != 32 || guid[:16] != channelGUIDPrefix {
		return 0, false
	}
	n, err := strconv.ParseUint(guid[16:], 16, 64)
	return n, err == nil
}

var channelGUIDPrefix = func() string {
	guid, _ := ids.StringGUID(ids.Channel, "channel")
	return guid[:16]
}()

func (s *Service) channelGUIDs(ctx context.Context) (*channelGUIDs, error) {
	lineup, err := s.channelSummaries(ctx)
	if err != nil {
		return nil, err
	}
	if known := s.guids.Load(); known != nil && len(known.lineup) == len(lineup) && (len(lineup) == 0 || &known.lineup[0] == &lineup[0]) {
		return known, nil
	}
	index := &channelGUIDs{lineup: lineup, at: make(map[uint64]int32, len(lineup))}
	for i, c := range lineup {
		if !c.Enabled {
			continue
		}
		guid, err := ids.StringGUID(ids.Channel, c.ID)
		if err != nil {
			continue
		}
		n, _ := guidNumber(guid)
		if _, twice := index.at[n]; twice {
			index.at[n] = -1
		} else {
			index.at[n] = int32(i)
		}
	}
	s.guids.Store(index)
	return index, nil
}

// find returns the only channel with an identity. more says that there are others.
func (g *channelGUIDs) find(guid string) (id string, more bool) {
	n, ok := guidNumber(strings.ToLower(guid))
	if !ok {
		return "", false
	}
	switch i, ok := g.at[n]; {
	case !ok:
		return "", false
	case i < 0:
		return "", true
	default:
		return g.lineup[i].ID, false
	}
}

// ChannelByGUID reads the enabled channel with an identity. more says that several have it:
// then none of them is meant.
func (s *Service) ChannelByGUID(ctx context.Context, guid string) (c Channel, found, more bool, err error) {
	index, err := s.channelGUIDs(ctx)
	if err != nil {
		return c, false, false, err
	}
	id, more := index.find(guid)
	if id == "" {
		return c, false, more, nil
	}
	rows, err := s.o.DB.QueryContext(ctx, `SELECT data FROM livetv_channels WHERE id=?`, id)
	if err != nil {
		return c, false, false, err
	}
	defer rows.Close()
	if rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return c, false, false, err
		}
		if err := json.Unmarshal(raw, &c); err != nil {
			return c, false, false, err
		}
		found = c.Enabled
	}
	return c, found, false, rows.Err()
}

// GuideChannelIDsByGUID resolves requested identities in input order. Unknown and ambiguous
// ones drop out.
func (s *Service) GuideChannelIDsByGUID(ctx context.Context, guids []string) ([]string, error) {
	index, err := s.channelGUIDs(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, guid := range guids {
		if id, _ := index.find(guid); id != "" {
			out = append(out, id)
		}
	}
	return out, nil
}
