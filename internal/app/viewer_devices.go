package app

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("frontend_viewer_devices", 1, `CREATE TABLE frontend_viewer_devices (viewer_id BIGINT NOT NULL, surface TEXT NOT NULL, device_id TEXT NOT NULL, name TEXT NOT NULL, product TEXT NOT NULL, version TEXT NOT NULL, credential_hash TEXT NOT NULL, credential_listed INTEGER NOT NULL, last_seen BIGINT NOT NULL, PRIMARY KEY(viewer_id,surface,device_id));
CREATE INDEX frontend_viewer_devices_device ON frontend_viewer_devices(surface,device_id);
CREATE INDEX frontend_viewer_devices_seen ON frontend_viewer_devices(last_seen);`)
	store.RegisterViewerTable("frontend_viewer_devices", "frontend_viewer_devices", "viewer_id", store.ViewerMergeMove, "surface", "device_id")
}

const (
	// viewerDeviceWindow is how long a device stays listed after it last connected.
	viewerDeviceWindow = 30 * 24 * time.Hour
	// viewerDeviceInterval is how often a connected device is written again.
	viewerDeviceInterval = time.Hour
	// viewerDeviceCredentialInterval bounds the writes of an app that takes
	// turns between two credentials.
	viewerDeviceCredentialInterval = time.Minute

	viewerDeviceCacheCap = 4096
	// viewerDeviceRefreshWait is how long opening the list waits for plex.tv.
	viewerDeviceRefreshWait = 3 * time.Second
)

type viewerDeviceKey struct {
	viewer  int64
	surface frontend.Protocol
	id      string
}

type viewerDevice struct {
	viewerDeviceKey
	name, product, version string
	credential             string // hash; empty for a sign-in without one
	seen                   time.Time
}

type refusedDevice struct {
	surface    frontend.Protocol
	id         string
	credential string
}

// viewerDevices remembers which devices a viewer connects with on a surface
// whose sign-in Ether did not issue. Plex apps carry a plex.tv token, so no
// grant names them, and plex.tv lists an account's devices only to that account.
//
// What plex.tv does name is the credentials that open this server: one for each
// device of the owner, one for each account it is shared with. A device that
// used one of them is listed only while plex.tv still names it. An app that
// signs out without telling plex.tv, and one device of a shared account, leave
// no trace there: those go when their credential is refused, or once they
// stopped connecting.
type viewerDevices struct {
	db  *sql.DB
	log *slog.Logger
	now func() time.Time
	// named returns which of these credential hashes plex.tv names.
	named  func(ctx context.Context, hashes []string) (map[string]bool, error)
	writes *store.Outbox[viewerDeviceKey, viewerDevice]
	// refusals has its own queue: anyone can send a refused credential, and a
	// flood of them must not push out what signed-in devices reported.
	refusals *store.Outbox[refusedDevice, time.Time]
	mu       sync.Mutex
	queued   map[viewerDeviceKey]viewerDevice
}

func newViewerDevices(db *sql.DB, log *slog.Logger, named func(context.Context, []string) (map[string]bool, error), now func() time.Time) *viewerDevices {
	if now == nil {
		now = time.Now
	}
	d := &viewerDevices{db: db, log: log, now: now, named: named, queued: map[viewerDeviceKey]viewerDevice{}}
	d.writes = store.NewOutbox(store.OutboxOptions[viewerDeviceKey, viewerDevice]{
		SQLiteDB: db,
		Name:     "viewer devices", Logger: log, Cap: 1024, Timeout: time.Second,
		MinBackoff: 100 * time.Millisecond, MaxBackoff: 500 * time.Millisecond,
		Apply: d.record,
	})
	d.refusals = store.NewOutbox(store.OutboxOptions[refusedDevice, time.Time]{
		SQLiteDB: db,
		Name:     "refused viewer devices", Logger: log, Cap: 256, Timeout: time.Second,
		MinBackoff: 100 * time.Millisecond, MaxBackoff: 500 * time.Millisecond,
		Apply: d.forget,
	})
	return d
}

func deviceCredentialHash(credential string) string {
	if credential == "" {
		return ""
	}
	return auth.HashToken(credential)
}

// observe notes an authenticated request. It never waits for the database.
func (d *viewerDevices) observe(viewerID int64, surface frontend.Protocol, device frontend.Device, credential string) {
	next := viewerDevice{
		viewerDeviceKey: viewerDeviceKey{viewerID, surface, strings.TrimSpace(device.ID)},
		name:            device.DeviceName, product: device.Product, version: device.Version, credential: deviceCredentialHash(credential), seen: d.now(),
	}
	if viewerID <= 0 || next.id == "" || max(len(next.id), len(next.name), len(next.product), len(next.version)) > 512 {
		return
	}
	d.mu.Lock()
	last, known := d.queued[next.viewerDeviceKey]
	if known {
		// Some requests of an app name less than others.
		next.name = cmp.Or(next.name, last.name)
		next.product = cmp.Or(next.product, last.product)
		next.version = cmp.Or(next.version, last.version)
		interval := viewerDeviceInterval
		if next.credential != last.credential {
			interval = viewerDeviceCredentialInterval
		}
		if next.name == last.name && next.product == last.product && next.version == last.version && next.seen.Sub(last.seen) < interval {
			d.mu.Unlock()
			return
		}
	} else if len(d.queued) >= viewerDeviceCacheCap {
		clear(d.queued)
	}
	d.queued[next.viewerDeviceKey] = next
	d.mu.Unlock()
	d.writes.Enqueue(next.viewerDeviceKey, next)
}

// refuse notes that a surface turned down the credential a device sent. Only
// the credential the device is listed with takes it off the list, so nobody
// can hide another device by naming it.
func (d *viewerDevices) refuse(surface frontend.Protocol, deviceID, credential string) {
	key := refusedDevice{surface, strings.TrimSpace(deviceID), deviceCredentialHash(credential)}
	if key.id == "" || len(key.id) > 512 || key.credential == "" {
		return
	}
	d.mu.Lock()
	for k, v := range d.queued {
		if k.surface == key.surface && k.id == key.id && v.credential == key.credential {
			// List it again at once should the credential be accepted later.
			delete(d.queued, k)
		}
	}
	d.mu.Unlock()
	d.refusals.Enqueue(key, d.now())
}

func (d *viewerDevices) forget(ctx context.Context, key refusedDevice, at time.Time) error {
	_, err := d.db.ExecContext(ctx, `DELETE FROM frontend_viewer_devices WHERE surface=? AND device_id=? AND credential_hash=? AND last_seen<=?`,
		string(key.surface), key.id, key.credential, at.UnixMilli())
	return err
}

func (d *viewerDevices) record(ctx context.Context, key viewerDeviceKey, v viewerDevice) error {
	named, err := d.named(ctx, []string{v.credential})
	if err != nil {
		return err
	}
	_, err = d.db.ExecContext(ctx, `INSERT INTO frontend_viewer_devices(viewer_id,surface,device_id,name,product,version,credential_hash,credential_listed,last_seen) VALUES(?,?,?,?,?,?,?,?,?)
ON CONFLICT(viewer_id,surface,device_id) DO UPDATE SET
name=COALESCE(NULLIF(excluded.name,''),frontend_viewer_devices.name),
product=COALESCE(NULLIF(excluded.product,''),frontend_viewer_devices.product),
version=COALESCE(NULLIF(excluded.version,''),frontend_viewer_devices.version),
credential_hash=excluded.credential_hash,
credential_listed=excluded.credential_listed,
last_seen=excluded.last_seen
WHERE frontend_viewer_devices.last_seen<=excluded.last_seen`,
		key.viewer, string(key.surface), key.id, v.name, v.product, v.version, v.credential, store.BoolInt(named[v.credential]), v.seen.UnixMilli())
	return err
}

// list returns the devices a viewer connected with lately, most recent first.
// They have no hash: Ether cannot sign them out.
func (d *viewerDevices) list(ctx context.Context, viewerID int64) ([]identity.GrantInfo, error) {
	since := d.now().Add(-viewerDeviceWindow).UnixMilli()
	// Pending first, so a write committing in between is in one of the two.
	pending := d.writes.PendingValues()
	rows, err := d.db.QueryContext(ctx, `SELECT surface,device_id,name,product,version,last_seen,credential_hash,credential_listed FROM frontend_viewer_devices WHERE viewer_id=? AND last_seen>=?`, viewerID, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	devices := map[viewerDeviceKey]identity.GrantInfo{}
	credentials := map[viewerDeviceKey]string{} // of the devices that used a named one
	for rows.Next() {
		var v identity.GrantInfo
		var credential string
		var listed int
		if err := rows.Scan(&v.Surface, &v.DeviceID, &v.Client, &v.Product, &v.Version, &v.LastUsed, &credential, &listed); err != nil {
			return nil, err
		}
		key := viewerDeviceKey{viewerID, frontend.Protocol(v.Surface), v.DeviceID}
		devices[key] = v
		if listed != 0 {
			credentials[key] = credential
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	if len(credentials) > 0 {
		named, err := d.named(ctx, slices.Collect(maps.Values(credentials)))
		if err != nil {
			return nil, err
		}
		for key, credential := range credentials {
			if !named[credential] {
				delete(devices, key)
			}
		}
	}
	for _, v := range pending {
		if v.viewer == viewerID && v.seen.UnixMilli() >= devices[v.viewerDeviceKey].LastUsed {
			devices[v.viewerDeviceKey] = identity.GrantInfo{Surface: string(v.surface), DeviceID: v.id, Client: v.name, Product: v.product, Version: v.version, LastUsed: v.seen.UnixMilli()}
		}
	}
	out := make([]identity.GrantInfo, 0, len(devices))
	for _, v := range devices {
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b identity.GrantInfo) int {
		return cmp.Or(cmp.Compare(b.LastUsed, a.LastUsed), cmp.Compare(a.DeviceID, b.DeviceID))
	})
	return out, nil
}

// listFresh is list after reading again which credentials plex.tv names. An
// answer that fails or takes too long leaves the list as last known.
func (d *viewerDevices) listFresh(ctx context.Context, viewerID int64, refresh func(context.Context) error) ([]identity.GrantInfo, error) {
	devices, err := d.list(ctx, viewerID)
	if err != nil || len(devices) == 0 {
		return devices, err
	}
	refreshCtx, cancel := context.WithTimeout(ctx, viewerDeviceRefreshWait)
	defer cancel()
	if err := refresh(refreshCtx); err != nil {
		d.log.DebugContext(ctx, "Plex credentials not refreshed for the device list", "err", err)
		return devices, nil
	}
	return d.list(ctx, viewerID)
}

// connectedDevices lists the devices of a viewer that hold no grant. plex.tv
// pushes no message when one device of the owner signs out, so the owner's
// list asks; for anyone else a single device's sign-out changes nothing there.
func (a *App) connectedDevices(ctx context.Context, viewerID int64) ([]identity.GrantInfo, error) {
	if owner, err := a.users.Owner(ctx); err != nil || owner.ID != viewerID || a.registrar == nil {
		return a.viewerDevices.list(ctx, viewerID)
	}
	return a.viewerDevices.listFresh(ctx, viewerID, a.registrar.SyncFriendsOnUnknownToken)
}

func (d *viewerDevices) prune(ctx context.Context) (int64, error) {
	return store.PruneBatched(ctx, store.BackgroundDB(d.db), `DELETE FROM frontend_viewer_devices WHERE (viewer_id,surface,device_id) IN (SELECT viewer_id,surface,device_id FROM frontend_viewer_devices WHERE last_seen<? ORDER BY last_seen LIMIT ?)`, d.now().Add(-viewerDeviceWindow).UnixMilli())
}

func (d *viewerDevices) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := errors.Join(d.writes.Close(ctx), d.refusals.Close(ctx)); err != nil {
		d.log.Warn("viewer devices still pending at shutdown", "err", err)
	}
}
