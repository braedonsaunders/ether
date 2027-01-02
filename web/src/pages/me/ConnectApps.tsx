import { ConsoleImage } from "../../components/ConsoleImage";
import {
  ConnectionField,
  ConnectionQR,
  PairingCodeField,
  PairingRequests,
  useConnectApps,
} from "../../components/AdapterPairing";
import { Drawer } from "../../components/Drawer";
import { useState } from "react";
import { Badge, Button, SettingsSection, buttonVariants } from "@braedonsaunders/appkit-ui";
import { ChevronRight } from "lucide-react";
import {
  PlexMark,
  JellyfinMark,
  EmbyMark,
  SiloMark,
  householdIcon,
  protocolMark,
} from "../../components/integration-brands";
import { StremioMark } from "../sources/marks";
import { VelaRow, useVela } from "./VelaRow";
import { t } from "../../i18n";

type Connection = {
  surface: string;
  url: string;
  username?: string;
  password?: string;
  token?: string;
  qr: string;
};
const names: Record<string, string> = {
  plex: "Plex",
  jellyfin: "Jellyfin",
  emby: "Emby",
  silo: "Silo",
  stremio: "Stremio",
  webdav: "WebDAV",
  m3u: "M3U",
  xtream: "Xtream",
};

/** Few people need these: on the viewer page they share one line under the rest. */
const isRare = (id: string, protocolHint?: string) =>
  ["webdav", "m3u", "xtream"].includes(id) || protocolHint === "subsonic";

/** The apps a viewer can also sign in to with their own username and password. */
const takesOwnPassword = (id: string) => id === "jellyfin" || id === "emby";

function isSafeLogo(logo?: string): logo is string {
  return typeof logo === "string" && /^(https?:|data:image\/|\/)/.test(logo);
}

export function ConnectApps(props: { base: string; token: string; manageLogins?: boolean }) {
  // A secret belongs to one viewer, even if a mint finishes after navigation.
  return <ConnectAppsSession key={`${props.base}\u0000${props.token}`} {...props} />;
}

function ConnectAppsSession({
  base,
  token,
  manageLogins = false,
}: {
  base: string;
  token: string;
  manageLogins?: boolean;
}) {
  const { apps, adapters, error: loadError, refreshApps } = useConnectApps(base, token);
  // The owner's list for one viewer (manageLogins) stays as it is.
  const vela = useVela(manageLogins ? "" : token);
  const [selectedApp, setSelectedApp] = useState<string>();
  const [connection, setConnection] = useState<Connection>();

  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  function appName(id: string): string {
    if (id === "xtream") return t("IPTV apps (Xtream)");
    if (names[id]) return names[id];
    const adapterName =
      adapters[id]?.name?.trim() || (id.startsWith("plugin:") ? id.split(":").at(-1) : id);
    return adapterName === "subsonic" ? "Subsonic" : adapterName || id;
  }
  function openApp(id: string) {
    setSelectedApp(id);
    setConnection(undefined);
    setError("");
  }
  function closeDrawer() {
    if (busy) return;
    setSelectedApp(undefined);
    setConnection(undefined);
    setError("");
  }
  async function create(surface: string) {
    setConnection(undefined);
    setError("");
    setBusy(true);
    try {
      const response = await fetch(`/ether/api${base}/apps/${encodeURIComponent(surface)}`, {
        method: "POST",
        headers: { Authorization: `Bearer ${token}`, "X-Ether-Request": "1" },
      });
      if (!response.ok) {
        const body = (await response.json().catch(() => ({}))) as {
          error?: { code?: string; message?: string };
        };
        if (body.error?.code === "stremio_https_required") {
          setError(
            t(
              "Stremio needs HTTPS. Ask the server owner to give this server a secure (HTTPS) address, then try again.",
            ),
          );
          return;
        }
        if (body.error?.code === "address_unavailable") {
          setError(
            t(
              "Server address unavailable. Ask the server owner to set a reachable server address, then try again.",
            ),
          );
          return;
        }
        throw new Error();
      }
      setConnection((await response.json()) as Connection);
    } catch {
      setError(t("The request could not be completed. Try again."));
    } finally {
      setBusy(false);
    }
  }
  const visibleApps = apps.filter(
    (id) =>
      Boolean(names[id] || adapters[id] || id.startsWith("plugin:")) &&
      !(manageLogins && (id === "xtream" || adapters[id]?.auth === "query_credentials")),
  );
  if (!visibleApps.length && !vela && !loadError) return null;
  const rareApps = manageLogins
    ? []
    : visibleApps.filter(
        (id) => isRare(id, adapters[id]?.protocolHint) && !adapters[id]?.pending?.length,
      );
  const listedApps = visibleApps.filter((id) => !rareApps.includes(id));
  const activePending = selectedApp ? (adapters[selectedApp]?.pending ?? []) : [];
  const mark = (id: string) =>
    id === "plex" ? (
      <PlexMark />
    ) : id === "jellyfin" ? (
      <JellyfinMark />
    ) : id === "emby" ? (
      <EmbyMark />
    ) : id === "silo" ? (
      <SiloMark />
    ) : id === "stremio" ? (
      <StremioMark />
    ) : isSafeLogo(adapters[id]?.logo) ? (
      <ConsoleImage
        src={adapters[id]?.logo}
        alt=""
        aria-hidden
        className="block size-7 rounded-md object-contain"
      />
    ) : (
      (protocolMark(adapters[id]?.protocolHint) ?? householdIcon(id))
    );
  return (
    <>
      <SettingsSection
        title={t("Connect apps")}
        description={
          !manageLogins && visibleApps.some(takesOwnPassword)
            ? t(
                "Use your own username and password in Jellyfin and Emby, or create a connection: a separate password for one device that you can revoke under Devices.",
              )
            : undefined
        }
      >
        {visibleApps.length > 0 || vela ? (
          <ul className="divide-y divide-border">
            {vela ? <VelaRow address={vela} token={token} /> : null}
            {listedApps.map((id) => {
              const pendingCount = adapters[id]?.pending?.length ?? 0;
              return (
                <li key={id}>
                  <button
                    type="button"
                    aria-label={appName(id)}
                    className="flex w-full min-w-0 items-center justify-between gap-3 px-5 py-3.5 text-left transition-colors hover:bg-surface-hover focus-visible:outline-2 focus-visible:outline-offset-[-2px] focus-visible:outline-primary"
                    onClick={() => openApp(id)}
                  >
                    <span className="flex min-w-0 items-center gap-3">
                      <span aria-hidden="true" className="shrink-0">
                        {mark(id)}
                      </span>
                      <span className="min-w-0 truncate text-sm font-medium text-fg">
                        {appName(id)}
                      </span>
                      {pendingCount > 0 ? (
                        <Badge variant="warning" className="shrink-0">
                          {t("Waiting for approval")}
                        </Badge>
                      ) : null}
                    </span>
                    <ChevronRight
                      size={16}
                      aria-hidden="true"
                      className="shrink-0 text-fg-subtle"
                    />
                  </button>
                </li>
              );
            })}
            {rareApps.length > 0 ? (
              <li className="flex flex-wrap gap-2 px-5 py-3">
                {rareApps.map((id) => (
                  <Button
                    key={id}
                    type="button"
                    size="sm"
                    variant="outline"
                    aria-label={appName(id)}
                    onClick={() => openApp(id)}
                  >
                    <span aria-hidden className="shrink-0 [&>*]:size-4 [&>*]:rounded-sm">
                      {mark(id)}
                    </span>
                    {id === "xtream" ? t("IPTV") : appName(id)}
                  </Button>
                ))}
              </li>
            ) : null}
          </ul>
        ) : null}
        {loadError ? (
          <p role="alert" className="px-5 py-4 text-sm text-danger">
            {loadError}
          </p>
        ) : null}
      </SettingsSection>
      <Drawer
        open={Boolean(selectedApp)}
        onClose={closeDrawer}
        title={connection ? t("Connection created") : selectedApp ? appName(selectedApp) : ""}
        description={connection ? appName(connection.surface) : undefined}
        size="lg"
        footer={
          selectedApp === "plex" ? (
            <a
              className={buttonVariants({ variant: "default" })}
              href="https://app.plex.tv"
              target="_blank"
              rel="noreferrer"
            >
              {t("Open Plex")}
            </a>
          ) : connection ? (
            <>
              {connection.surface === "stremio" ? (
                <a
                  className={buttonVariants({ variant: "outline" })}
                  href={connection.url.replace(/^https?:\/\//, "stremio://")}
                >
                  {t("Open in Stremio")}
                </a>
              ) : null}
              <Button type="button" onClick={closeDrawer}>
                {t("Done")}
              </Button>
            </>
          ) : selectedApp ? (
            <>
              <Button variant="outline" type="button" disabled={busy} onClick={closeDrawer}>
                {t("Cancel")}
              </Button>
              <Button type="button" disabled={busy} onClick={() => void create(selectedApp)}>
                {t("Create connection")}
              </Button>
            </>
          ) : undefined
        }
      >
        {selectedApp === "plex" ? (
          <p className="text-sm text-fg-muted">
            {t("Sign in with your Plex account to connect to this server.")}
          </p>
        ) : connection ? (
          <div className="min-w-0 space-y-5">
            <p className="text-sm text-fg-muted">{t("This secret is shown only once.")}</p>
            {!manageLogins && connection.password && takesOwnPassword(connection.surface) ? (
              <p className="text-sm text-fg-muted">
                {t(
                  "This password works only on the device you set up. Your own password keeps working.",
                )}
              </p>
            ) : null}
            <ConnectionField label={t("Server URL")} value={connection.url} />
            {connection.username && (
              <ConnectionField label={t("Username")} value={connection.username} />
            )}
            {connection.password && (
              <ConnectionField label={t("Password")} value={connection.password} />
            )}
            {connection.token && <ConnectionField label={t("Token")} value={connection.token} />}
            {adapters[connection.surface]?.pairing && (
              <PairingCodeField
                key={connection.surface}
                base={base}
                surface={connection.surface}
                token={token}
              />
            )}
            {connection.qr && <ConnectionQR key={connection.qr} src={connection.qr} />}
          </div>
        ) : selectedApp ? (
          <div className="min-w-0 space-y-5">
            <p className="text-sm text-fg-muted">
              {t(
                "Create a new connection to get your server address and sign-in details for {app}.",
                { app: appName(selectedApp) },
              )}
            </p>
            {adapters[selectedApp]?.pairing && (
              <PairingRequests
                key={selectedApp}
                base={base}
                surface={selectedApp}
                token={token}
                pending={activePending}
                refreshApps={refreshApps}
                disabled={busy}
              />
            )}
            {error ? (
              <p role="alert" className="text-sm text-danger">
                {error}
              </p>
            ) : null}
          </div>
        ) : null}
      </Drawer>
    </>
  );
}
