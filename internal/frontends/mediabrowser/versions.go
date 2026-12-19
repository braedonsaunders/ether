package mediabrowser

import (
	"encoding/hex"
	"errors"
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/caps"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

// versionScope uses the same host-verified network and device policy as playback.
func (i *instance) versionScope(r *http.Request, viewer *frontend.Viewer) (frontend.VersionScope, error) {
	dev := device(r)
	scope := frontend.VersionScope{Viewer: viewer, Device: dev, Protocol: i.protocol}
	if i.host.Capabilities == nil {
		return scope, errors.New("version handles unavailable")
	}
	result, err := i.host.Capabilities.Build(i.identityContext(r), frontend.CapabilityRequest{Viewer: viewer, Device: caps.DeviceInfo{Protocol: i.protocol, ClientID: dev.ID, Product: dev.Client, Platform: dev.Platform, DeviceName: dev.DeviceName, Version: dev.Version}, UserAgent: r.UserAgent()})
	scope.Caps = result.Client
	return scope, err
}

// In resolveSourceStored, notStored reports that this request already
// found no selector for the handle.
func (i *instance) resolveSourceStored(r *http.Request, scope frontend.VersionScope, handle string, notStored bool) (frontend.RatingKey, string, string, error) {
	// Item lists hand out version handles. Check those before detail handles so
	// a play does not pay for a detail-source miss on every start.
	var versionErr error
	if notStored {
		versionErr = frontend.ErrNotFound
	} else if i.host.VersionHandles != nil {
		if target, err := i.host.VersionHandles.Resolve(i.identityContext(r), scope, handle); err == nil && target.Item != 0 {
			return target.Item, "version", target.Release, nil
		} else {
			versionErr = err
		}
	}
	if planner, ok := i.host.Sessions.(frontend.DetailPlanner); ok {
		if target, err := planner.ResolveDetailSource(i.identityContext(r), scope, handle); err == nil && target.Item != 0 && target.ETag != "" {
			return target.Item, "detail", target.ETag, nil
		}
	}
	if versionErr != nil {
		return 0, "", "", versionErr
	}
	return 0, "", "", frontend.ErrNotFound
}

// sourceParent names the title of any version or detail-source id this
// surface issued to the viewer's device, still offered or not. version
// reports that the id named a version. It never names a release: the id may
// be stale, so a caller that opens a source must resolve it separately.
func (i *instance) sourceParent(r *http.Request, scope frontend.VersionScope, handle string) (item frontend.RatingKey, version bool) {
	if !versionShaped(handle) {
		return 0, false
	}
	// A detail-source id is a random UUID with a stored row: check that
	// exact row first. A stale version id names its parent only in its own
	// claims, which a random UUID could happen to decode as.
	if dr, ok := i.host.Sessions.(frontend.StaleDetailResolver); ok {
		if item, err := dr.ResolveStaleDetailParent(i.identityContext(r), scope, handle); err == nil && item != 0 {
			return item, false
		}
	}
	if sr, ok := i.host.VersionHandles.(frontend.StaleVersionResolver); ok {
		if item, err := sr.ResolveStaleParent(i.identityContext(r), scope, handle); err == nil && item != 0 {
			return item, true
		}
	}
	return 0, false
}

// versionShaped reports whether id has the UUIDv4 shape of every version
// and detail-source id a Jellyfin or Emby surface issues (dashed or not).
// Rating-key, view, person, channel and programme GUIDs never have it, so
// those ids skip the version lookups.
func versionShaped(id string) bool {
	if len(id) == 36 {
		if id[8] != '-' || id[13] != '-' || id[18] != '-' || id[23] != '-' {
			return false
		}
		id = strings.ReplaceAll(id, "-", "")
	}
	if len(id) != 32 {
		return false
	}
	b, err := hex.DecodeString(id)
	return err == nil && b[6]>>4 == 4 && b[8]>>6 == 2
}

// itemRef is what the item id of a route names.
type itemRef struct {
	key frontend.RatingKey
	// version and release are set when the id is a version still offered:
	// the client picked that version and opened it as the item.
	version, release string
}

// resolveItemID is the one resolver for the item id of a Jellyfin or Emby
// item route. Clients reuse a picked version's MediaSource Id as the item id:
// Jellyfin Web opens /Items/{versionId} and then calls Similar, Trickplay,
// PlaybackInfo, UserData, Images and the rest with it. So an id is either
// the title's own GUID or the id of a version or detail source this surface
// showed the viewer's device, and both name the title. A version that is no
// longer offered (a re-search or warm-up replaced its release) still names
// its title; only its version is dropped.
//
// selection asks for the picked version too (the item detail page);
// other routes only need the title, and read it without the offer check.
func (i *instance) resolveItemID(r *http.Request, viewer *frontend.Viewer, wireID string, selection bool) (itemRef, bool) {
	if key, err := ids.ParseRatingKeyGUID(wireID); err == nil {
		return itemRef{key: key}, true
	}
	if viewer == nil || !versionShaped(wireID) {
		return itemRef{}, false
	}
	scope, ok := i.listScope(r, viewer)
	if !ok {
		return itemRef{}, false
	}
	if !selection {
		if key, _ := i.sourceParent(r, scope, wireID); key != 0 {
			return itemRef{key: key}, true
		}
	}
	if i.host.VersionHandles != nil {
		if target, err := i.host.VersionHandles.Resolve(i.identityContext(r), scope, wireID); err == nil && target.Item != 0 {
			return itemRef{key: target.Item, version: wireID, release: target.Release}, true
		}
		if target, ok := i.resolveListedItem(r, scope, wireID); ok {
			return itemRef{key: target.Item, version: wireID, release: target.Release}, true
		}
	}
	if selection {
		if key, _ := i.sourceParent(r, scope, wireID); key != 0 {
			return itemRef{key: key}, true
		}
	}
	return itemRef{}, false
}

// itemKey is resolveItemID for routes that only need the title.
func (i *instance) itemKey(r *http.Request, viewer *frontend.Viewer, wireID string) (frontend.RatingKey, error) {
	ref, ok := i.resolveItemID(r, viewer, wireID, false)
	if !ok || ref.key == 0 {
		return 0, frontend.ErrNotFound
	}
	return ref.key, nil
}

// The broker accepts both dashed and undashed UUID handles.
func sameVersionHandle(a, b string) bool {
	return strings.EqualFold(strings.ReplaceAll(a, "-", ""), strings.ReplaceAll(b, "-", ""))
}

// resolvePlaybackSource can recover a previously issued version after it drops
// out of the menu. The broker checks the stored parent and current policy
// again before opening a source.
func (i *instance) resolvePlaybackSource(r *http.Request, scope frontend.VersionScope, key frontend.RatingKey, handle string) (frontend.RatingKey, string, string, error) {
	return i.finishPlaybackSource(r, scope, key, handle, i.lookupStoredSource(r, scope, handle))
}

// storedSourceLookup is the read-only first step of resolvePlaybackSource.
type storedSourceLookup struct {
	looked bool
	target frontend.VersionTarget
	err    error
}

// lookupStoredSource maps the selector without preparing a source. This can
// run alongside item authorization.
func (i *instance) lookupStoredSource(r *http.Request, scope frontend.VersionScope, handle string) storedSourceLookup {
	stored, ok := i.host.VersionHandles.(frontend.StoredVersionLookup)
	if !ok {
		return storedSourceLookup{}
	}
	target, err := stored.LookupStoredVersion(i.identityContext(r), scope, handle)
	return storedSourceLookup{looked: true, target: target, err: err}
}

func (i *instance) finishPlaybackSource(r *http.Request, scope frontend.VersionScope, key frontend.RatingKey, handle string, lookup storedSourceLookup) (frontend.RatingKey, string, string, error) {
	if lookup.looked {
		if prior := lookup.target; lookup.err == nil && prior.Item != 0 && !prior.Item.IsPluginKey() && (key == 0 || prior.Item == key) {
			return prior.Item, "version", prior.Release, nil
		}
	}
	notStored := lookup.looked && errors.Is(lookup.err, frontend.ErrVersionNotStored)
	return i.resolveSourceForStored(r, scope, key, handle, notStored)
}

// resolvedPlaybackSource is one resolvePlaybackSource success.
type resolvedPlaybackSource struct {
	target    frontend.RatingKey
	kind, tag string
}

// startStoredSourceLookup runs lookupStoredSource on its own goroutine, or
// returns nil when the handles have no stored lookup. The channel is
// buffered, so an abandoned lookup never blocks.
func (i *instance) startStoredSourceLookup(r *http.Request, scope frontend.VersionScope, handle string) <-chan storedSourceLookup {
	if _, ok := i.host.VersionHandles.(frontend.StoredVersionLookup); !ok {
		return nil
	}
	out := make(chan storedSourceLookup, 1)
	go func() { out <- i.lookupStoredSource(r, scope, handle) }()
	return out
}

// requestedPlaybackVersion is the version handle PlaybackInfo resolves for a
// catalogue item (no live channel, not an extra, item id not itself a
// handle): MediaSourceId from the query, else the body, unless it names the
// item itself. "" when there is none or the query is malformed (the handler
// rejects that later).
func requestedPlaybackVersion(r *http.Request, bodySource, wireID string, key frontend.RatingKey) string {
	sourceID := bodySource
	if values := route.Query(r.URL.Query(), "MediaSourceId"); len(values) > 1 {
		return ""
	} else if len(values) == 1 {
		sourceID = values[0]
	}
	if sourceID == "" || strings.EqualFold(sourceID, wireID) {
		return ""
	}
	if parsed, err := ids.ParseRatingKeyGUID(sourceID); err == nil && parsed == key {
		return ""
	}
	return sourceID
}
