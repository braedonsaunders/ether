package app

import (
	"context"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/plugins/studio"
)

// extendRuntime owns the descriptor registry and the tool catalogue that the
// console, Ask Ether, MCP and the plugin host share (docs/extend/SPEC.md §5.9,
// §5.10). Owned by WS0; workstreams register through their own files.
type extendRuntime struct {
	registry *extend.Registry
	tools    *tools.Catalogue
}

// buildExtensibility constructs the registry, registers every built-in
// descriptor and tool, then builds the console stream, the plugin host and
// the agent, in that order: each later part may use the earlier ones.
func (a *App) buildExtensibility(ctx context.Context, cfg config.Config) {
	step := a.startupStep("extension descriptors and tools")
	a.extendRT = &extendRuntime{registry: extend.New(), tools: tools.NewCatalogue()}
	a.optionalStartup(ctx, "extension-registry", "Add-on settings", a.registerBuiltinDescriptors(a.extendRT.registry))
	a.optionalStartup(ctx, "agent-tools", "Assistant tools", a.registerBuiltinTools(a.extendRT.tools))
	var err error
	a.streamRT, err = a.buildConsoleStream(ctx, cfg)
	a.optionalStartup(ctx, "console-stream", "Live console updates", err)
	step()
	step = a.startupStep("flows and plugins")
	a.buildFlows()
	a.pluginsRT, err = a.buildPlugins(ctx, cfg)
	a.optionalStartup(ctx, "plugins", "Add-ons", err)
	if a.pluginsRT != nil {
		a.pluginsRT.pluginitems.SetMetadataObserver(func(ctx context.Context, keys []core.RatingKey) {
			if err := a.favorites.RepairTitleRoles(ctx, keys); err != nil {
				a.log.Warn("Could not fill favorite roles", "error", err)
			}
		})
	}
	step()
	step = a.startupStep("assistant transcript upgrade")
	_, err = a.migrateAssistantTranscripts(ctx)
	a.optionalStartup(ctx, "assistant-transcripts", "Assistant history upgrade", err)
	step()
	step = a.startupStep("live events and agent")
	a.buildLiveEvents()
	a.buildLoudness()
	// Add-ons entered before they had one home move into installed
	// add-ons; playback never waits on it.
	migrationCtx, stopMigration := context.WithCancel(context.WithoutCancel(ctx))
	var migration backgroundGroup
	a.closers = append(a.closers, func() {
		stopMigration()
		migration.Wait()
	})
	migration.start(func() {
		if err := a.favorites.BackfillRoles(migrationCtx); err != nil && migrationCtx.Err() == nil {
			a.log.Warn("Could not fill favorite roles", "error", err)
		}
	})
	migration.start(func() {
		mctx, cancel := context.WithTimeout(migrationCtx, 5*time.Minute)
		defer cancel()
		a.migrateLegacyStremio(mctx)
		if migrationCtx.Err() == nil {
			a.reapplyAddonIndexers()
		}
	})
	if a.pluginsRT != nil && a.pluginsRT.cat != nil {
		err := a.pluginsRT.cat.RegisterTools(a.extendRT.tools)
		a.optionalStartup(ctx, "marketplace-tools", "Marketplace tools", err)
	}

	if a.pluginsRT != nil && a.pluginsRT.studio != nil {
		err := studio.RegisterTools(a.extendRT.tools, studio.ToolDeps{Studio: a.pluginsRT.studio, Registry: a.extendRT.registry, TextResolver: a.pluginTextResolver(), Manager: a.pluginsRT.mgr})
		a.optionalStartup(ctx, "studio-tools", "Studio tools", err)
	}
	a.agentRT, err = a.buildAgent(ctx, cfg)
	a.optionalStartup(ctx, "assistant", "Ask Ether", err)
	step()
}

// extensibilityHandlers mounts owner API subtrees (under /ether/api/).
func (a *App) extensibilityHandlers(m map[string]http.Handler) {
	if a.extendRT == nil {
		return
	}
	m["extend/registry"] = route.Leaf(extend.Handler(a.extendRT.registry, a.pluginTextResolver()))
	a.consoleStreamHandlers(m)
	a.pluginHandlers(m)
	a.agentHandlers(m)
	a.mcpHandlers(m)
}

// mountExtensibility mounts routes that do not use owner-token auth: the MCP
// endpoint (MCP grants) and the plugin tunnel and host API (plugin
// credentials). Hosted MCP machine endpoints bypass proxy SSO.
func (a *App) mountExtensibility(mux *http.ServeMux) {
	a.mountMCP(mux)
	a.mountPlugins(mux)
}
