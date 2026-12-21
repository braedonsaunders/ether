import { apiFetch } from "./api";

export type WebPlayerID = "vela" | "jellyfin";
type Players = { available: boolean; players: { id: WebPlayerID; url: string }[] };

export const webPlayerPreferenceKey = "ether.web-player";

/** The web player chosen beside the console's Watch button (Vela unless Jellyfin was picked). */
export function preferredWebPlayer(): WebPlayerID {
  try {
    return localStorage.getItem(webPlayerPreferenceKey) === "jellyfin" ? "jellyfin" : "vela";
  } catch {
    return "vela";
  }
}

/** The 32-hex item id Vela and Jellyfin use for a rating key (kind Item = 1, then the key). */
export function itemGUID(ratingKey: number | string): string | undefined {
  try {
    const key = BigInt(ratingKey);
    if (key <= 0n || key >= 1n << 63n) return undefined;
    return "0000000000000001" + key.toString(16).padStart(16, "0");
  } catch {
    return undefined;
  }
}

/** Opens a title in the preferred web player, signed in with a one-time web code. A player
 *  that is not set up falls back to the other one. Returns false when nothing could open. */
export async function openTitleInWebPlayer(ratingKey: number | string): Promise<boolean> {
  const item = itemGUID(ratingKey);
  if (!item) return false;
  const tab = window.open("about:blank", "_blank");
  if (!tab) return false;
  tab.opener = null;
  try {
    const list = await apiFetch<Players>("/web-player");
    const offered = list.available ? list.players : [];
    const id = offered.find((p) => p.id === preferredWebPlayer())?.id ?? offered[0]?.id;
    if (!id) throw new Error("No web player");
    const result = await apiFetch<Players>(`/web-player?app=${id}`, { method: "POST", body: "{}" });
    const player = result.players.find((candidate) => candidate.id === id);
    if (!player) throw new Error("Player unavailable");
    const target = new URL(player.url, window.location.href);
    const args = new URLSearchParams(target.hash.slice(1));
    args.set("console", window.location.origin + "/ether/");
    args.set("item", item);
    target.hash = args.toString();
    tab.location.replace(target.href);
    return true;
  } catch {
    tab.close();
    return false;
  }
}
