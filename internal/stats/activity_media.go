package stats

import (
	"context"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// PluginMediaLookup names what the plays of one page were: the media class of
// each plugin item, and the name of each installed app. The plugin packages
// own those tables and import this one, so the server hands the lookup in. It
// reads through db, which may be the page's own snapshot.
type PluginMediaLookup func(ctx context.Context, db HistoryReader, items []core.RatingKey, apps []string) (map[core.RatingKey]core.MediaClass, map[string]string, error)

// setActivityMedia fills in the plugin fields of plays. A page of films and
// episodes asks nothing.
func (s *Service) setActivityMedia(ctx context.Context, db HistoryReader, plays []Play) error {
	var items []core.RatingKey
	var apps []string
	for i := range plays {
		key := core.RatingKey(plays[i].Key)
		if plays[i].PluginItem = key.IsPluginKey(); plays[i].PluginItem {
			items = append(items, key)
		}
		if app, ok := strings.CutPrefix(string(plays[i].ClientProtocol), "plugin:"); ok {
			apps = append(apps, app)
		}
	}
	if s.opts.PluginMedia == nil || len(items)+len(apps) == 0 {
		return nil
	}
	classes, names, err := s.opts.PluginMedia(ctx, db, items, apps)
	if err != nil {
		return fmt.Errorf("read plugin media of plays: %w", err)
	}
	for i := range plays {
		plays[i].MediaClass = classes[core.RatingKey(plays[i].Key)]
		if app, ok := strings.CutPrefix(string(plays[i].ClientProtocol), "plugin:"); ok {
			plays[i].PluginName = names[app]
		}
	}
	return nil
}
