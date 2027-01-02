package adapters

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
)

const (
	relatedCallDeadline = 8 * time.Second
	relatedMemoMax      = 4096
	relatedHitTTL       = 6 * time.Hour
	relatedMissTTL      = time.Hour
	// A failed call rests this long before the next opening asks again,
	// so a hanging plugin costs one shared try per title, not one per
	// viewer opening.
	relatedFailTTL  = 30 * time.Second
	relatedMaxItems = 100
)

// relatedNow is the memo clock (tests override it via SetRelatedNow).
var relatedNow = time.Now

type relatedKey struct {
	key     core.RatingKey
	purpose string
}

type relatedMemo struct {
	at    time.Time
	label string
	keys  []core.RatingKey
	done  chan struct{} // closed when the call finishes
	// err is set only when the call itself failed (the plugin was away,
	// its answer was unreadable, or storing it failed). A failed memo is
	// handed to its waiters and dropped, never held as a miss: only a
	// successful empty answer is a miss worth keeping.
	err error
	// drop marks a call that ended only because Ether is shutting
	// down: it leaves neither an answer nor a failure behind.
	drop bool
}

// relatedMemos is a bounded memo and in-flight table of plugin related-item
// calls, owned by a single KindCatalog so rating keys from separate stores
// never collide.
type relatedMemos struct {
	mu sync.Mutex
	m  map[relatedKey]*relatedMemo
}

// RelatedAvailable reports whether the item's kind answers purpose.
func (c *KindCatalog) RelatedAvailable(ctx context.Context, key core.RatingKey, purpose string) bool {
	if c == nil || c.items == nil || !key.IsPluginKey() {
		return false
	}
	_, libID, err := c.items.GetByKey(ctx, key)
	if err != nil {
		return false
	}
	rec, err := c.items.GetKindByLibrary(ctx, libID)
	return err == nil && rec.Decl.Related.Answers(purpose)
}

// Related asks the item's kind plugin for items related to it ("similar" or
// "continuation"), stores them (pinned, like live search results) and returns
// them in order. One call per item and purpose is in flight; answers are held
// for six hours (misses for one). wait bounds how long the caller waits: the
// call itself runs on to completion in the background and fills the memo, so
// the next ask is instant.
func (c *KindCatalog) Related(ctx context.Context, key core.RatingKey, purpose string, limit int, wait time.Duration) (string, []core.Title, error) {
	if c == nil || c.items == nil || c.mgr == nil || !key.IsPluginKey() {
		return "", nil, core.ErrNotFound
	}
	if purpose != "similar" && purpose != "continuation" {
		return "", nil, core.ErrNotFound
	}
	item, libID, err := c.items.GetByKey(ctx, key)
	if err != nil {
		return "", nil, core.ErrNotFound
	}
	rec, err := c.items.GetKindByLibrary(ctx, libID)
	if err != nil || !rec.Decl.Related.Answers(purpose) {
		return "", nil, core.ErrNotFound
	}
	lib, err := c.libs.Get(ctx, libID)
	if err != nil {
		return "", nil, core.ErrNotFound
	}
	if limit <= 0 || limit > relatedMaxItems {
		limit = 25
	}
	mk := relatedKey{key, purpose}
	c.relatedMemos.mu.Lock()
	if c.relatedMemos.m == nil {
		c.relatedMemos.m = map[relatedKey]*relatedMemo{}
	}
	memo := c.relatedMemos.m[mk]
	if memo != nil {
		select {
		case <-memo.done:
			if memo.drop || memo.err != nil && relatedNow().Sub(memo.at) > relatedFailTTL {
				delete(c.relatedMemos.m, mk)
				memo = nil
				break
			}
			ttl := relatedMissTTL
			if len(memo.keys) > 0 {
				ttl = relatedHitTTL
			}
			if memo.err == nil && relatedNow().Sub(memo.at) > ttl {
				memo = nil
			}
		default:
		}
	}
	if memo == nil {
		if len(c.relatedMemos.m) >= relatedMemoMax {
			for k, m := range c.relatedMemos.m {
				select {
				case <-m.done:
					delete(c.relatedMemos.m, k)
				default:
				}
				if len(c.relatedMemos.m) < relatedMemoMax {
					break
				}
			}
		}
		memo = &relatedMemo{done: make(chan struct{})}
		c.relatedMemos.m[mk] = memo
		if !c.background.Start(func(ctx context.Context) {
			c.fetchRelated(ctx, rec.PluginID, rec.KindKey, item, purpose, limit, memo)
		}) {
			delete(c.relatedMemos.m, mk)
			c.relatedMemos.mu.Unlock()
			return "", nil, context.Canceled
		}
	}
	c.relatedMemos.mu.Unlock()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-memo.done:
	case <-timer.C:
		return "", nil, core.ErrNotAvailable
	case <-ctx.Done():
		return "", nil, ctx.Err()
	}
	if memo.drop {
		// The call ended only because Ether is shutting down: leave
		// nothing behind for the next start to mistake for an answer.
		c.relatedMemos.mu.Lock()
		if c.relatedMemos.m[mk] == memo {
			delete(c.relatedMemos.m, mk)
		}
		c.relatedMemos.mu.Unlock()
		return "", nil, core.ErrNotAvailable
	}
	if memo.err != nil {
		// The call failed, so this answer says nothing about related
		// items. Give the waiters the failure but keep the memo for
		// relatedFailTTL, so every opening in that window is answered
		// at once instead of sending the plugin another request.
		return "", nil, memo.err
	}
	if len(memo.keys) == 0 {
		return "", nil, core.ErrNotFound
	}
	stored := make([]core.KindItem, 0, len(memo.keys))
	for _, k := range memo.keys {
		if it, _, err := c.items.GetByKey(ctx, k); err == nil {
			stored = append(stored, it)
		}
	}
	return memo.label, c.projectItems(ctx, rec, lib, stored), nil
}

func (c *KindCatalog) fetchRelated(parent context.Context, pluginID, kindKey string, item core.KindItem, purpose string, limit int, memo *relatedMemo) {
	defer func() {
		memo.at = relatedNow()
		close(memo.done)
	}()
	ctx, cancel := context.WithTimeout(parent, relatedCallDeadline)
	defer cancel()
	fail := func(err error) {
		if parent.Err() != nil {
			memo.drop = true // shutting down: no failure is left behind
			return
		}
		memo.err = fmt.Errorf("related items from %s: %v: %w", pluginID, err, core.ErrNotAvailable)
	}
	body, err := json.Marshal(map[string]any{"item": item, "purpose": purpose, "limit": limit})
	if err != nil {
		fail(err)
		return
	}
	resp, err := c.mgr.Call(ctx, pluginID, plugins.Request{Method: http.MethodPost, Path: "/ether/v1/kinds/" + kindKey + "/related", Body: body})
	if err != nil {
		fail(err)
		return
	}
	if resp.Status != http.StatusOK {
		fail(fmt.Errorf("plugin answered HTTP %d", resp.Status))
		return
	}
	var answer struct {
		Label string          `json:"label"`
		Items []core.KindItem `json:"items"`
		Order []string        `json:"order"`
	}
	if err := json.Unmarshal(resp.Body, &answer); err != nil {
		fail(err)
		return
	}
	if len(answer.Items) == 0 {
		return // a successful empty answer is the one real miss
	}
	if len(answer.Items) > 4*relatedMaxItems {
		answer.Items = answer.Items[:4*relatedMaxItems]
	}
	if _, err := c.items.UpsertPinnedItems(ctx, pluginID, kindKey, answer.Items); err != nil {
		c.log.Debug("related upsert failed", "plugin", pluginID, "kind", kindKey, "err", err)
		fail(err)
		return
	}
	// The answer lists what to show in order; supporting items (an album a
	// track needs, its artist) may come with it. "order" names them when
	// given, else every item of the purpose's kind of thing is shown.
	order := answer.Order
	if len(order) == 0 {
		for _, it := range answer.Items {
			if purpose == "continuation" && !it.Playable {
				continue
			}
			if purpose == "similar" && it.Level != item.Level {
				continue
			}
			order = append(order, it.ID)
		}
	}
	inAnswer := make(map[string]bool, len(answer.Items))
	for _, it := range answer.Items {
		inAnswer[it.ID] = true
	}
	keys := make([]core.RatingKey, 0, min(len(order), limit))
	seen := map[core.RatingKey]bool{item.Key: true}
	for _, id := range order {
		if len(keys) >= limit {
			break
		}
		id = strings.TrimSpace(id)
		stored, _, err := c.items.GetByExternal(ctx, pluginID, kindKey, id)
		if err != nil {
			if inAnswer[id] {
				// Just upserted above, so a lookup error here is the
				// store or the deadline failing, not absence: keeping
				// the empty result would turn it into a miss.
				fail(err)
				return
			}
			continue
		}
		if seen[stored.Key] || (purpose == "continuation" && !stored.Playable) {
			continue
		}
		seen[stored.Key] = true
		keys = append(keys, stored.Key)
	}
	memo.label = strings.TrimSpace(answer.Label)
	memo.keys = keys
}
