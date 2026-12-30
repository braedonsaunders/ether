package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/mediacheck"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.RegisterAfter("xtream_connections", "sessions", "auth")
	store.Register("xtream_connections", 1, `CREATE TABLE sessions_xtream_connections (
 grant_reference TEXT PRIMARY KEY,
 viewer_id INTEGER NOT NULL REFERENCES auth_users(id) ON DELETE CASCADE,
 target TEXT NOT NULL,
 peer TEXT NOT NULL,
 expires INTEGER NOT NULL
 ); CREATE INDEX sessions_xtream_connections_expiry ON sessions_xtream_connections(expires);`)
	store.Register("xtream_connections", 2, `CREATE TABLE sessions_xtream_connections_counted (
 grant_reference TEXT NOT NULL,
 viewer_id INTEGER NOT NULL REFERENCES auth_users(id) ON DELETE CASCADE,
 target TEXT NOT NULL, peer TEXT NOT NULL, expires INTEGER NOT NULL,
 PRIMARY KEY(grant_reference,target)
 );
 INSERT INTO sessions_xtream_connections_counted SELECT grant_reference,viewer_id,target,peer,expires FROM sessions_xtream_connections;
 DROP TABLE sessions_xtream_connections;
 ALTER TABLE sessions_xtream_connections_counted RENAME TO sessions_xtream_connections;
 CREATE INDEX sessions_xtream_connections_expiry ON sessions_xtream_connections(expires);
 CREATE INDEX sessions_xtream_connections_viewer ON sessions_xtream_connections(viewer_id,expires);`)
	store.Register("xtream_connections", 3, `ALTER TABLE sessions_xtream_connections ADD COLUMN device_id TEXT NOT NULL DEFAULT ''; ALTER TABLE sessions_xtream_connections ADD COLUMN created INTEGER NOT NULL DEFAULT 0; UPDATE sessions_xtream_connections SET created=expires-30000;`)
	store.RegisterViewerTable("xtream_connections", "sessions_xtream_connections", "viewer_id", store.ViewerMergeDrop)
}

const (
	xtreamConnectionTTL       = 30 * time.Second
	xtreamConnectionHeartbeat = 10 * time.Second
	// xtreamLeaseKeep is how long the row of a stream that is over stays, so that the next
	// one of its place gets a higher number.
	xtreamLeaseKeep = time.Hour
)

// xtreamLease tells the app and the other servers of a cluster that a stream plays. It
// refuses and ends nothing: who may play is decided where the channel or film opens. A login
// has one row for each device and place. Its number says whose it is: a stream renews and
// ends only what it counted itself. The row ends with its stream, or by itself.
type xtreamLease struct {
	b    *Broker
	db   *sql.DB
	mu   sync.Mutex
	row  xtreamLeaseWrite
	over bool
}

func (l *xtreamLease) renew(ctx context.Context) error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.over {
		return nil
	}
	now := l.b.deps.Now().UnixMilli()
	l.row.now, l.row.expires = now, now+xtreamConnectionTTL.Milliseconds()
	number, err := l.b.writeXtreamLease(ctx, l.db, l.row)
	if err == nil {
		l.row.number = number
	}
	return err
}

// end takes back what the stream counted, and nothing of another one's. Nobody waits for
// the database.
func (l *xtreamLease) end() {
	if l == nil {
		return
	}
	end := func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.over {
			return
		}
		l.over = true
		if l.row.number == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		l.row.now = l.b.deps.Now().UnixMilli()
		l.row.expires = l.row.now
		if _, err := l.b.writeXtreamLease(ctx, l.db, l.row); err != nil && l.b.deps.OnEventError != nil {
			l.b.deps.OnEventError(fmt.Errorf("end of an Xtream stream: %w", err)) // it runs out
		}
	}
	if l.b.queuesXtream(l.db) {
		end()
		return
	}
	go end()
}

// leaseOf is that of the stream behind a link; nil if there is none.
func (b *Broker) leaseOf(binding string) *xtreamLease {
	b.mu.Lock()
	defer b.mu.Unlock()
	if s := b.sessions[b.lazySessions[binding].id]; s != nil {
		return s.xtreamLease
	}
	return nil
}

// startXtream counts a stream that is about to open. The lease of a link stays that of the
// place the link was given to, and follows its viewer to another network.
func (s *lazyStreams) startXtream(ctx context.Context, r *http.Request, ref string, viewer int64, place string, req frontend.PlanRequest) (*xtreamLease, error) {
	peer, target, err := xtreamBinding(r, place, xtreamTarget(req))
	if err != nil {
		return nil, err
	}
	l := &xtreamLease{b: s.broker, db: s.db, row: xtreamLeaseWrite{xtreamLeaseKey: xtreamLeaseKey{ref, target}, viewer: viewer, peer: peer, device: req.Device.ID}}
	return l, l.renew(ctx)
}

// countXtream goes on counting a stream for as long as a request for it is under way. It
// fails once the login may not play any more. lease can come later, or be another one's when
// this request joins a stream.
func (s *lazyStreams) countXtream(r *http.Request, reference string, viewer int64, lease *atomic.Pointer[xtreamLease]) (context.Context, func(), error) {
	peer, _, err := xtreamBinding(r, "", "")
	if err != nil {
		return nil, nil, err
	}
	update := func(ctx context.Context) error {
		// The question doesn't name the address: a viewer who changes networks while
		// the database is away goes on like one who doesn't.
		return mediacheck.Check(ctx, "lease", func(ctx context.Context) error {
			if _, _, err := s.xtreamLimits(ctx, s.db, reference, viewer); err != nil {
				return err
			}
			l := lease.Load()
			l.follow(peer)
			return l.renew(ctx)
		})
	}
	if err := update(r.Context()); err != nil {
		return nil, nil, err
	}
	// Renew long file responses as well as HLS segment activity. Cancellation
	// also stops the goroutine; Close waits for it so no process work is orphaned.
	ctx, cancel := context.WithCancel(r.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(xtreamConnectionHeartbeat)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if answered(ctx, s.databaseAway, update) != nil {
					cancel()
					return
				}
			}
		}
	}()
	return ctx, func() { cancel(); <-done }, nil
}

// follow notes where the app asks from now.
func (l *xtreamLease) follow(peer string) {
	if l != nil {
		l.mu.Lock()
		l.row.peer = peer
		l.mu.Unlock()
	}
}

func (s *lazyStreams) AppConnections(ctx context.Context, credential string) (int, error) {
	if s.protocol != "xtream" {
		return 0, fmt.Errorf("unavailable")
	}
	ref, viewer, err := s.grants.GrantReference(ctx, "xtream", credential)
	if err != nil || viewer == nil {
		return 0, fmt.Errorf("unauthorized")
	}
	if s.broker.xtreamWrites != nil {
		now := s.broker.deps.Now().UnixMilli()
		rows, err := s.localXtreamLeases(ctx, viewer.ID, now)
		count := 0
		for _, row := range rows {
			if row.ref == ref && row.expires > now {
				count++
			}
		}
		return count, err
	}
	var count int
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions_xtream_connections WHERE grant_reference=? AND viewer_id=? AND expires>?`, ref, viewer.ID, s.broker.deps.Now().UnixMilli()).Scan(&count)
	return count, err
}

func xtreamBinding(r *http.Request, place, target string) (string, string, error) {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if ip, ok := frontend.ClientIP(r.Context()); ok {
		peer = ip.String()
		err = nil
	}
	if err != nil {
		return "", "", fmt.Errorf("invalid stream peer")
	}
	peer = lazyHash(peer)
	return peer, lazyHash(cmp.Or(place, peer) + "/" + target), nil
}

// DefersAppConnectionAdmission lets the playback redirect defer admission
// until its stateless link is followed. Direct archive delivery still admits
// at the authenticated route.
func (s *lazyStreams) DefersAppConnectionAdmission() bool {
	return s.protocol == "xtream" && s.statelessLinks
}

// PrepareAppConnection checks that the login may play, and counts what it asks for.
func (s *lazyStreams) PrepareAppConnection(r *http.Request, credential string, req frontend.PlanRequest) error {
	ref, v, err := s.xtreamConnectionGrant(r.Context(), credential, req)
	if err != nil {
		return err
	}
	if _, _, err := s.xtreamLimits(r.Context(), s.db, ref, v.ID); err != nil {
		return err
	}
	_, err = s.startXtream(r.Context(), r, ref, v.ID, "", req) // it runs out by itself
	return err
}

func xtreamTarget(req frontend.PlanRequest) string {
	return strconv.FormatInt(int64(req.Item), 10) + "/" + req.Channel + "/" + req.Device.ID
}

func (s *lazyStreams) RenewAppConnection(r *http.Request, credential string, req frontend.PlanRequest) (context.Context, func(), error) {
	ref, viewer, err := s.xtreamConnectionGrant(r.Context(), credential, req)
	if err != nil {
		return nil, nil, err
	}
	if _, _, err := s.xtreamLimits(r.Context(), s.db, ref, viewer.ID); err != nil {
		return nil, nil, err
	}
	started, err := s.startXtream(r.Context(), r, ref, viewer.ID, "", req)
	if err != nil {
		return nil, nil, err
	}
	var lease atomic.Pointer[xtreamLease]
	lease.Store(started)
	return s.countXtream(r, ref, viewer.ID, &lease)
}

func (s *lazyStreams) xtreamConnectionGrant(ctx context.Context, credential string, req frontend.PlanRequest) (string, *core.Viewer, error) {
	if s.protocol != "xtream" || req.Viewer == nil || req.Protocol != s.protocol {
		return "", nil, core.ErrUnauthorized
	}
	ref, v, err := s.grants.GrantReference(ctx, "xtream", credential)
	if err != nil || v == nil || v.ID != req.Viewer.ID {
		return "", nil, core.ErrUnauthorized
	}
	return ref, v, nil
}

// AppConnectionLimit exposes the same effective cap used by durable admission.
func (s *lazyStreams) AppConnectionLimit(ctx context.Context, credential string) (int, error) {
	if s.protocol != "xtream" {
		return 0, core.ErrUnauthorized
	}
	ref, v, err := s.grants.GrantReference(ctx, "xtream", credential)
	if err != nil || v == nil {
		return 0, core.ErrUnauthorized
	}
	viewerLimit, deviceLimit, err := s.xtreamLimits(ctx, s.db, ref, v.ID)
	if err != nil {
		return 0, err
	}
	if viewerLimit == 0 || deviceLimit > 0 && deviceLimit < viewerLimit {
		return deviceLimit, nil
	}
	return viewerLimit, nil
}

type xtreamQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (s *lazyStreams) xtreamLimits(ctx context.Context, q xtreamQuerier, ref string, id int64) (int, int, error) {
	var viewerLimit, deviceLimit int
	err := q.QueryRowContext(ctx, `SELECT u.stream_limit,g.xtream_stream_limit FROM auth_users u JOIN identity_grants g ON g.viewer_id=u.id WHERE u.id=? AND g.hash=? AND g.surface='xtream' AND g.revoked=0 AND g.expires>? AND u.active=1`, id, ref, s.broker.deps.Now().UnixMilli()).Scan(&viewerLimit, &deviceLimit)
	if err != nil {
		return 0, 0, err
	}
	viewer := &core.Viewer{ID: id, StreamLimit: viewerLimit}
	if s.broker.deps.StreamLimit != nil {
		viewerLimit = s.broker.deps.StreamLimit(viewer)
	} else if viewerLimit < 0 {
		viewerLimit = 0
	}
	return viewerLimit, deviceLimit, nil
}

// awayLeft is how long an app has asked another server for nothing of a playback when that
// counts as left there. A request that is under way renews its lease every
// xtreamConnectionHeartbeat.
const awayLeft = 22 * time.Second

// LeftAway lists what an Xtream login plays from the same address on other servers. A device
// is left only when nothing of it asks any more: its playbacks end together.
func (b *Broker) LeftAway(ctx context.Context, viewer int64, caps core.ClientCaps) (left []core.FilmLeaver) {
	if b.cluster == nil || caps.Protocol != "xtream" || caps.App == "" {
		return nil
	}
	now := b.deps.Now()
	rows, err := b.deps.DB.QueryContext(ctx, `SELECT device_id,MAX(expires) FROM sessions_xtream_connections WHERE viewer_id=? AND expires>?
GROUP BY device_id HAVING MAX(CASE WHEN peer=? THEN 1 ELSE 0 END)=1`,
		viewer, now.UnixMilli(), lazyHash(caps.ClientIP))
	if err != nil {
		return nil
	}
	defer rows.Close()
	for rows.Next() {
		var device string
		var expires int64
		if rows.Scan(&device, &expires) != nil {
			return nil
		}
		if !strings.HasPrefix(device, caps.App+"-") || device == caps.ClientID || b.playsHere(viewer, device) {
			continue
		}
		asked := time.UnixMilli(expires).Add(-xtreamConnectionTTL)
		left = append(left, core.FilmLeaver{ID: device, Client: device, App: caps.App, LeftIn: max(awayLeft-now.Sub(asked), 0)})
	}
	return left
}

func (b *Broker) playsHere(viewer int64, device string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, s := range b.sessions {
		if s.public.ViewerID == viewer && s.public.Protocol == "xtream" && s.public.Device.ID == device {
			return true
		}
	}
	return false
}

// EndLeftAway ends such a playback, unless its viewer has come back meanwhile.
func (b *Broker) EndLeftAway(ctx context.Context, viewer int64, caps core.ClientCaps, device string) bool {
	u, err := b.deps.ActiveViewer(ctx, viewer)
	if err != nil {
		return false
	}
	access := frontend.SessionAccess{Viewer: u, Protocol: "xtream", Device: core.Device{ID: device}}
	streams, err := b.Sessions(ctx, access)
	if err != nil {
		return false
	}
	if !slices.ContainsFunc(b.LeftAway(ctx, viewer, caps), func(l core.FilmLeaver) bool { return l.ID == device && l.LeftIn <= 0 }) {
		return false
	}
	ended := false
	for _, stream := range streams {
		if stream.Protocol == "xtream" && stream.Device.ID == device && ctx.Err() == nil && b.Stop(ctx, access, stream.ID) == nil {
			ended = true
		}
	}
	return ended
}
