import { useCallback } from "react";
import { t } from "../../i18n";
import { ViewerPreference, type PreferenceProps } from "./ViewerPreference";

export function HeartWatchlist({ owner, ...props }: PreferenceProps) {
  const line = owner ? t("The heart is the watchlist") : t("My heart is my watchlist");
  return (
    <ViewerPreference
      {...props}
      heading={t("Heart in Jellyfin and Emby")}
      setting="heart-is-watchlist"
      line={line}
      description={t(
        "In Infuse, Jellyfin and Emby apps, the heart on a film or series adds it to the watchlist, and on an episode or season it adds the series. Favourites are kept and come back when this is off.",
      )}
    />
  );
}

async function portalCall(token: string, enabled?: boolean): Promise<{ enabled: boolean }> {
  const res = await fetch("/ether/api/me/heart-watchlist", {
    method: enabled === undefined ? "GET" : "POST",
    headers: {
      Authorization: `Bearer ${token}`,
      "X-Ether-Request": "1",
      ...(enabled === undefined ? {} : { "Content-Type": "application/json" }),
    },
    body: enabled === undefined ? undefined : JSON.stringify({ enabled }),
  });
  if (!res.ok) throw new Error(String(res.status));
  const data = (await res.json()) as { enabled?: unknown } | null;
  return { enabled: data?.enabled === true };
}

/** The viewer's own switch on /ether/me. */
export function PortalHeartWatchlist({ token }: { token: string }) {
  const load = useCallback(() => portalCall(token), [token]);
  const save = useCallback((enabled: boolean) => portalCall(token, enabled), [token]);
  return <HeartWatchlist load={load} save={save} />;
}
