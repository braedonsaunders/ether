package collections

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// EtherRowPlugin is the installed plugin metadata used by Collection Studio.
type EtherRowPlugin struct {
	Name    string
	Enabled bool
}

// SetEtherRowPlugins binds the plugin inventory during server startup.
func (s *Service) SetEtherRowPlugins(list func(context.Context) (map[string]EtherRowPlugin, error)) {
	s.rowPlugins = list
}

func (s *Service) etherRowPlugins(ctx context.Context) (map[string]EtherRowPlugin, error) {
	if s.rowPlugins == nil {
		return nil, nil
	}
	return s.rowPlugins(ctx)
}

func etherRowPlugin(src core.CollectionSource) (id string, fromPlugin bool) {
	if src.Kind == EtherRowSource("shelf") {
		return src.List, true
	}
	if rest, ok := strings.CutPrefix(src.Kind, EtherRowSource("plugin:")); ok {
		id, _, _ = strings.Cut(rest, "/")
		return id, true
	}
	return "", false
}

func (s *Service) etherStudioView(row *specRow, plugins map[string]EtherRowPlugin) (core.CollectionSpec, bool) {
	v := row.view()
	src, dynamic := etherSource(v)
	if !dynamic {
		return v, true
	}
	v.Updates = "live"
	if k, ok := s.kindRegistry().Lookup(src.Kind); ok {
		if kind, ok := k.(etherRowKind); ok {
			if kind.info.Personal {
				v.Updates = "viewer"
			}
			if v.Description == "" {
				v.Description = kind.info.Description
			}
		}
	}
	if id, fromPlugin := etherRowPlugin(src); fromPlugin && row.builtin {
		plugin, installed := plugins[id]
		if !installed || !plugin.Enabled {
			return v, false
		}
		v.RowPluginID, v.RowPluginName = id, plugin.Name
	}
	return v, true
}

// PruneEtherRowPlugins removes generated rows for uninstalled plugins and the
// old unscoped shelf records after the scoped copies have been created.
func (s *Service) PruneEtherRowPlugins(ctx context.Context) error {
	if s.rowPlugins == nil {
		return nil
	}
	plugins, err := s.etherRowPlugins(ctx)
	if err != nil {
		return err
	}
	return s.removeEtherRowPlugins(ctx, func(id string) bool {
		_, installed := plugins[id]
		return !installed
	})
}

// RemoveEtherRowPlugin removes a plugin's generated collections on uninstall.
func (s *Service) RemoveEtherRowPlugin(ctx context.Context, id string) error {
	return s.removeEtherRowPlugins(ctx, func(plugin string) bool { return id == plugin })
}

func (s *Service) removeEtherRowPlugins(ctx context.Context, remove func(string) bool) error {
	rows, err := s.readSpecRows(ctx, " WHERE id>=? AND builtin=1", etherRowIDBase)
	if err != nil {
		return err
	}
	for _, row := range rows {
		src, ok := etherSource(row.spec)
		if !ok {
			continue
		}
		id, fromPlugin := etherRowPlugin(src)
		if !fromPlugin || !remove(id) {
			continue
		}
		if err := s.purgeSpecs(ctx, "id=?", row.id); err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM collections_meta WHERE k=?`, "default:"+row.slug); err != nil {
			return err
		}
	}
	s.forgetRowMemo(ctx)
	return nil
}
