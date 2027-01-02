import { Badge, buttonVariants } from "@braedonsaunders/appkit-ui";
import { Users } from "lucide-react";
import { t } from "../../i18n";
import { useAsync } from "../../lib/hooks";

interface WatchTogetherRoom {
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
    if ((url.protocol !== "https:" && url.protocol !== "http:") || url.username || url.password)
      return "";
    return url.toString();
  } catch {
    return "";
  }
}

async function load(token: string, signal: AbortSignal): Promise<WatchTogetherInfo | null> {
  const res = await fetch("/ether/api/me/watch-together", {
    signal,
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
  const { data: info, error } = useAsync((signal) => load(token, signal), [], token);
  if (error || !info) return null;
  return (
    <section className="overflow-hidden rounded-xl border border-border bg-surface">
      <div className="flex flex-wrap items-center gap-3 px-5 py-3.5">
        <span aria-hidden className="grid size-7 shrink-0 place-items-center text-fg-muted">
          <Users size={20} />
        </span>
        <div className="min-w-0 flex-[1_1_7rem]">
          <h2 className="text-sm font-semibold text-fg">{t("Watch together")}</h2>
          {info.rooms.length === 0 ? (
            <p className="text-sm text-fg-muted">{t("No rooms open")}</p>
          ) : null}
        </div>
        <a
          className={buttonVariants({ variant: "outline", size: "sm" })}
          href={info.webUrl}
          target="_blank"
          rel="noreferrer"
        >
          {t("Open Jellyfin Web")}
        </a>
      </div>
      {info.rooms.length > 0 ? (
        <ul className="divide-y divide-border border-t border-border">
          {info.rooms.map((room, i) => (
            <li
              key={`${room.name}-${i}`}
              className="flex flex-wrap items-center justify-between gap-3 px-5 py-3 text-sm"
            >
              <span className="min-w-0 [overflow-wrap:anywhere]">
                <span className="block font-medium text-fg">{room.name || t("Watch party")}</span>
                <span className="block text-fg-muted">
                  {t("{count} in the room", { count: Number(room.members) || 0 })}
                </span>
              </span>
              <Badge variant={room.state === "playing" ? "success" : "secondary"}>
                {stateLabel(room.state)}
              </Badge>
            </li>
          ))}
        </ul>
      ) : null}
    </section>
  );
}
