import { Switch, toast } from "@braedonsaunders/appkit-ui";
import { useId, useState, type ReactNode } from "react";
import { Link } from "react-router-dom";
import { CopyButton } from "../../components/CopyButton";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { t, tx } from "../../i18n";
import { apiFetch, errorMessage } from "../../lib/api";
import { useAsync, useInterval } from "../../lib/hooks";
import { appBrandMark, classifyAppAddresses, type HubFrontendInfo } from "../apps/ConnectionHub";
import { LANViewer } from "../apps/LANViewer";
import type { PluginLiveEventsOverview } from "../plugins/types";
import {
  appTitle,
  librariesApi,
  type AppSwitchPatch,
  type Library,
  type PresentationAppKey,
  type SetupApp,
} from "./api";

/**
 * Turns a library on or off in one app. A library only its plugin serves has to
 * be let out first, which would show it in every other app too: those stay off.
 */
function appPatch(library: Library, app: PresentationAppKey, on: boolean): AppSwitchPatch {
  if (!on || !library.presentations.adapterOnly) return { [app]: on };
  const others = library.presentations.apps
    .filter((other) => other.available)
    .map((other) => [other.app, false] as const);
  return { adapterOnly: false, ...Object.fromEntries(others), [app]: true };
}

/**
 * The apps a setup step offers. Each has one switch, and what it needs to
 * connect shows under it while it is on.
 */
export function SetupApps({
  plugin,
  apps,
  copy,
  fields,
  signIn,
  onLeave,
}: {
  plugin: string;
  apps: SetupApp[];
  copy: (body: string) => ReactNode;
  fields: (keys: string[]) => ReactNode;
  signIn: (adapter: string) => ReactNode;
  onLeave: (to: string) => void;
}) {
  const labelId = useId();
  const endpoint = `/plugins/${encodeURIComponent(plugin)}`;
  const frontends = useAsync(
    (signal) => apiFetch<HubFrontendInfo[]>("/frontends", { signal }),
    [plugin],
  );
  // Read here: reloading the wizard's own copy would drop what is typed in the step.
  const setup = useAsync((signal) => librariesApi.setup(plugin, signal), [plugin]);
  const overview = useAsync(
    (signal) => apiFetch<PluginLiveEventsOverview>(`${endpoint}/live-events`, { signal }),
    [endpoint],
  );
  const [saving, setSaving] = useState(false);
  const infoOf = (id: string) => frontends.data?.find((info) => info.descriptor.id === id);

  // An app that was just turned on takes a moment to report its address.
  const waiting = apps.some(({ adapter }) => {
    const info = adapter ? infoOf(`plugin:${plugin}:${adapter}`) : undefined;
    return info?.enabled && !classifyAppAddresses(info.status).primary;
  });
  useInterval(() => void frontends.reload(), waiting ? 3000 : null);

  async function save(work: () => Promise<void>) {
    if (saving) return;
    setSaving(true);
    try {
      await work();
    } catch (err) {
      toast.error(errorMessage(err));
    } finally {
      setSaving(false);
    }
  }

  function adapterRow(adapter: string) {
    const id = `plugin:${plugin}:${adapter}`;
    const info = infoOf(id);
    if (!info) return null;
    const { primary } = classifyAppAddresses(info.status);
    return {
      name: info.descriptor.name,
      mark: appBrandMark(id, info.descriptor.logo, info.descriptor.protocolHint),
      enabled: info.enabled,
      toggle: async (enabled: boolean) => {
        await apiFetch(`/frontends/${id}/enabled`, {
          method: "PUT",
          body: JSON.stringify({ enabled }),
        });
        await frontends.reload();
      },
      // The app itself asks for no sign-in, so the owner chooses who it browses as.
      connect:
        info.descriptor.auth === "none_lan" ? (
          <>
            <SetupLANViewer id={id} />
            {primary ? (
              <div className="flex items-center justify-between gap-2">
                <div className="min-w-0">
                  <p className="text-xs text-fg-muted">{t("Server address")}</p>
                  <p className="break-all text-sm">{primary}</p>
                </div>
                <CopyButton value={primary} label={t("Server address")} />
              </div>
            ) : null}
          </>
        ) : (
          signIn(adapter)
        ),
    };
  }

  function etherRow(app: PresentationAppKey) {
    const shown = (setup.data?.libraries ?? []).flatMap((library) => {
      const state = library.presentations.apps.find((a) => a.app === app);
      return state?.available && !library.presentations.metadataOnly
        ? [{ library, enabled: state.enabled }]
        : [];
    });
    const screens = (overview.data?.screens ?? []).flatMap((screen) => {
      const enabled = screen.frontends.find((fe) => fe.id === app)?.enabled;
      return enabled === undefined ? [] : [{ screen, enabled }];
    });
    if (!shown.length && !screens.length) return null;
    const ids = app === "mediaBrowser" ? ["jellyfin", "emby"] : [app];
    const off = !!frontends.data && !ids.some((id) => infoOf(id)?.enabled);
    const name = appTitle(app);
    return {
      name,
      mark: appBrandMark(ids[0]!),
      enabled: (shown.length ? shown : screens).some((item) => item.enabled),
      toggle: async (enabled: boolean) => {
        try {
          for (const { library, enabled: was } of shown) {
            if (was === enabled) continue;
            const presentApps = appPatch(library, app, enabled);
            await librariesApi.patch(library.id, { presentApps });
          }
          for (const { screen, enabled: was } of screens) {
            if (was === enabled) continue;
            await apiFetch(`${endpoint}/screen-publish`, {
              method: "PUT",
              body: JSON.stringify({
                kind: screen.kind ?? "screen",
                id: screen.id,
                frontend: app,
                enabled,
              }),
            });
          }
        } finally {
          await Promise.all([setup.reload(), overview.reload()]);
        }
      },
      connect: off ? (
        <p className="text-sm text-fg-muted">
          {tx("{app} is off for the whole server. Turn it on in {link}.", {
            app: name,
            link: (
              <Link
                to="/apps"
                className="font-medium text-primary hover:underline"
                onClick={(event) => {
                  event.preventDefault();
                  onLeave("/apps");
                }}
              >
                {t("Apps")}
              </Link>
            ),
          })}
        </p>
      ) : null,
    };
  }

  const failed = frontends.error ?? setup.error ?? overview.error;
  if (failed) {
    return (
      <ErrorPanel
        error={failed}
        onRetry={() => {
          void frontends.reload();
          void setup.reload();
          void overview.reload();
        }}
      />
    );
  }
  if (!frontends.data || !setup.data || !overview.data) return <LoadingRows />;
  return (
    <ul className="divide-y divide-border rounded-xl border border-border bg-surface">
      {apps.map((entry) => {
        const key = entry.adapter ? `adapter:${entry.adapter}` : entry.app;
        const row = entry.adapter
          ? adapterRow(entry.adapter)
          : entry.app
            ? etherRow(entry.app)
            : null;
        if (!row) return null;
        return (
          <li key={key} className="space-y-3 px-4 py-3">
            <div className="flex items-center gap-3">
              <span className="flex size-8 shrink-0 items-center justify-center" aria-hidden>
                {row.mark}
              </span>
              <span
                id={`${labelId}-${key}`}
                className="min-w-0 flex-1 break-words text-sm font-medium text-fg"
              >
                {row.name}
              </span>
              <Switch
                aria-labelledby={`${labelId}-${key}`}
                checked={row.enabled}
                disabled={saving}
                onChange={(event) => {
                  const on = event.target.checked;
                  void save(() => row.toggle(on));
                }}
              />
            </div>
            {row.enabled ? (
              <>
                {entry.body ? copy(entry.body) : null}
                {row.connect}
                {entry.fields?.length ? fields(entry.fields) : null}
              </>
            ) : null}
          </li>
        );
      })}
    </ul>
  );
}

type FrontendSettings = Record<string, unknown> & { viewerId?: number };

/** The viewer an app without a sign-in browses as, saved when chosen. */
function SetupLANViewer({ id }: { id: string }) {
  const settings = useAsync(
    (signal) => apiFetch<FrontendSettings>(`/frontends/${id}/settings`, { signal }),
    [id],
  );
  const [saving, setSaving] = useState(false);
  async function choose(viewerId?: number) {
    setSaving(true);
    try {
      const { serverName: _name, port: _port, ...rest } = settings.data ?? {};
      await apiFetch(`/frontends/${id}/settings`, {
        method: "PUT",
        body: JSON.stringify({ ...rest, viewerId }),
      });
      await settings.reload();
    } catch (err) {
      toast.error(errorMessage(err));
    } finally {
      setSaving(false);
    }
  }
  if (settings.error) {
    return <ErrorPanel error={settings.error} onRetry={() => void settings.reload()} />;
  }
  if (!settings.data) return <LoadingRows />;
  return (
    <div className="rounded-xl border border-border">
      <p className="px-5 pt-3 text-sm font-medium text-fg">{t("Browse as")}</p>
      <LANViewer
        value={settings.data.viewerId}
        disabled={saving}
        onChange={(viewerId) => void choose(viewerId)}
      />
    </div>
  );
}
