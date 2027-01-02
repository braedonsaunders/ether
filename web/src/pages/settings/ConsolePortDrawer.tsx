import { useAppOptional } from "../../app-context";
import { environmentLockNote } from "./SchemaForm";
import { Button, SettingsSection, toast } from "@braedonsaunders/appkit-ui";
import { AlertTriangle } from "lucide-react";
import { useState } from "react";
import { DedicatedPortDrawer } from "../../components/DedicatedPortDrawer";
import { SettingsRow } from "../../components/SettingsRow";
import { t } from "../../i18n";
import { apiFetch } from "../../lib/api";
import { useAsync } from "../../lib/hooks";
import type { ConsoleListenerStatus, EtherConfig } from "../../lib/types";

const DEFAULT_CONSOLE_PORT = 8099;

export function ConsolePortSection() {
  const environmentLock = useAppOptional()?.boot?.environmentLocks?.["server.consolePort"];
  const [drawerOpen, setDrawerOpen] = useState(false);
  const state = useAsync(async () => {
    const [cfgRes, status] = await Promise.all([
      apiFetch<{ config?: EtherConfig } & Partial<EtherConfig>>("/config"),
      apiFetch<ConsoleListenerStatus>("/server/console-listener").catch(() => null),
    ]);
    const cfg = cfgRes.config ?? (cfgRes as EtherConfig);
    return { server: cfg.server, status };
  }, []);

  const serverPort = state.data?.status?.mainPort || state.data?.server?.port || 32400;
  const consolePort = state.data?.server?.consolePort ?? state.data?.status?.configuredPort ?? 0;
  const disableOnMain = Boolean(state.data?.server?.disableConsoleOnMainPort);
  const status = state.data?.status;
  const fallback = Boolean(status?.fallback);
  const activePort = status?.activePort || 0;

  let description: string;
  if (fallback && consolePort > 0) {
    description = t(
      "Dedicated port {port} could not bind, so the console stayed on Ether's main port ({mainPort}).",
      { port: String(consolePort), mainPort: String(serverPort) },
    );
  } else if (consolePort > 0 && disableOnMain) {
    description = t(
      "Listening on dedicated port {port}. /ether is turned off on Ether's main port.",
      { port: String(activePort || consolePort) },
    );
  } else if (consolePort > 0) {
    description = t("Listening on dedicated port {port} and Ether's main port ({mainPort}).", {
      port: String(activePort || consolePort),
      mainPort: String(serverPort),
    });
  } else {
    description = t(
      "Shared on Ether's main port. Use a dedicated port if your reverse proxy gives the owner console its own address.",
    );
  }

  async function save(next: { consolePort: number; disableConsoleOnMainPort: boolean }) {
    await apiFetch("/config/server", {
      method: "PUT",
      body: JSON.stringify(next),
    });
    const currentPort = typeof window !== "undefined" ? Number(window.location.port || 0) : 0;
    if (
      next.consolePort > 0 &&
      next.disableConsoleOnMainPort &&
      currentPort === serverPort &&
      typeof window !== "undefined"
    ) {
      const target = `${window.location.protocol}//${window.location.hostname}:${next.consolePort}/ether/`;
      toast.success(t("Owner console moved to port {port}", { port: String(next.consolePort) }), {
        description: t("Open {url} to keep managing Ether.", { url: target }),
      });
      return;
    }
    await state.reload();
  }

  return (
    <>
      <SettingsSection>
        {fallback ? (
          <div
            role="status"
            className="flex items-start gap-2.5 border-b border-warning/25 bg-warning/10 px-5 py-3 text-sm text-warning"
          >
            <AlertTriangle size={16} className="mt-0.5 shrink-0" aria-hidden />
            <span>
              {t(
                "Port {port} couldn't bind, so Ether kept the console on port {mainPort} to prevent lockout.",
                { port: String(consolePort), mainPort: String(serverPort) },
              )}
              {status?.error ? ` (${status.error})` : ""}
            </span>
          </div>
        ) : null}
        <SettingsRow
          setting="consolePort"
          title={t("Owner console port")}
          description={
            environmentLock ? (
              <>
                {description} {environmentLockNote(environmentLock)}
              </>
            ) : (
              description
            )
          }
          control={
            <div className="flex items-center gap-2">
              <span className="rounded-md border border-border bg-bg-subtle px-2.5 py-1 font-mono text-xs text-fg">
                {consolePort > 0 && !fallback ? activePort || consolePort : serverPort}
              </span>
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={state.loading && !state.data}
                onClick={() => setDrawerOpen(true)}
              >
                {consolePort > 0 ? t("Edit") : t("Set port")}
              </Button>
            </div>
          }
        />
      </SettingsSection>
      <DedicatedPortDrawer
        consolePort
        open={drawerOpen}
        onClose={() => setDrawerOpen(false)}
        port={consolePort > 0 ? consolePort : undefined}
        defaultPort={serverPort === DEFAULT_CONSOLE_PORT ? 8100 : DEFAULT_CONSOLE_PORT}
        lockNote={environmentLock ? environmentLockNote(environmentLock) : undefined}
        serveOnMainPort={!disableOnMain}
        serverPort={serverPort}
        onSave={({ port, serveOnMainPort }) =>
          save({ consolePort: port ?? 0, disableConsoleOnMainPort: !serveOnMainPort })
        }
      />
    </>
  );
}
