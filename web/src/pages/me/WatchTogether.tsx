import { Badge, SettingsSection, buttonVariants } from "@braedonsaunders/appkit-ui";
import { useEffect, useState } from "react";
import { SettingsRow } from "../../components/SettingsRow";
import { t } from "../../i18n";

export interface WatchTogetherRoom {
  name: string;
  state: string;
  members: number;
}

interface WatchTogetherInfo {
  webUrl: string;
  rooms: WatchTogetherRoom[];
}

function safeWebUrl(raw: unknown): string {
  if (typeof raw !== "string") return "";
  try {
    const url = new URL(raw);
    return url.protocol === "https:" || url.protocol === "http:" ? url.toString() : "";
  } catch {
    return "";
  }
}

async function load(token: string): Promise<WatchTogetherInfo | null> {
  const res = await fetch("/ether/api/me/watch-together", {
    headers: { Authorization: `Bearer ${token}` },
  });
  if (!res.ok) return null;
  const data = (await res.json()) as {
    available?: unknown;
    webUrl?: unknown;
    rooms?: unknown;
  } | null;
  const webUrl = safeWebUrl(data?.webUrl);
  if (data?.available !== true || !webUrl) return null;
  const rooms = Array.isArray(data.rooms)
    ? data.rooms.filter(
        (r): r is WatchTogetherRoom =>
          !!r && typeof r === "object" && typeof (r as WatchTogetherRoom).name === "string",
      )
    : [];
  return { webUrl, rooms };
}

function stateLabel(state: string): string {
  switch (state) {
    case "playing":
      return t("Playing");
    case "paused":
      return t("Paused");
    default:
      return t("Waiting");
  }
}

/**
 * Where a viewer watches with others: the Jellyfin Web app Ether serves,
 * whose SyncPlay rooms Silo Watch Party shares. Hidden when Jellyfin is off.
 */
export function WatchTogether({ token }: { token: string }) {
  const [info, setInfo] = useState<WatchTogetherInfo | null>(null);

  useEffect(() => {
    let active = true;
    setInfo(null);
    void load(token)
      .then((next) => active && setInfo(next))
      .catch(() => {
        // Keep the portal clean when rooms are unavailable.
      });
    return () => {
      active = false;
    };
  }, [token]);

  if (!info) return null;
  return (
    <SettingsSection title={t("Watch together")}>
      <SettingsRow
        title="Jellyfin Web"
        description={t(
          "Start or join a room with the SyncPlay button. Silo users join from Watch Party.",
        )}
        control={
          <a
            className={buttonVariants({ variant: "default", size: "sm" })}
            href={info.webUrl}
            target="_blank"
            rel="noreferrer"
          >
            {t("Open Jellyfin Web")}
          </a>
        }
      />
      <div className="space-y-2 px-5 py-4">
        <h3 className="text-sm font-medium text-fg">{t("Open rooms")}</h3>
        {info.rooms.length === 0 ? (
          <p className="text-sm text-fg-muted">{t("No rooms are open right now.")}</p>
        ) : (
          <ul className="space-y-2">
            {info.rooms.map((room, i) => (
              <li
                key={`${room.name}-${i}`}
                className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-border px-3 py-2 text-sm text-fg"
              >
                <span className="min-w-0 truncate font-medium">
                  {room.name || t("Watch party")}
                </span>
                <span className="flex items-center gap-2">
                  <Badge variant={room.state === "playing" ? "success" : "secondary"}>
                    {stateLabel(room.state)}
                  </Badge>
                  <span className="text-fg-muted">
                    {t("{count} in the room", { count: Number(room.members) || 0 })}
                  </span>
                </span>
              </li>
            ))}
          </ul>
        )}
      </div>
    </SettingsSection>
  );
}
