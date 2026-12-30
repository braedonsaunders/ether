import { t } from "../../i18n";
import { ViewerPreference, type PreferenceProps } from "./ViewerPreference";

export function FavoritesMirror({ owner, ...props }: PreferenceProps) {
  const line = owner
    ? t("Show favourites as a playlist in Plex.")
    : t("Show my favourites as a playlist in Plex.");
  return (
    <ViewerPreference
      {...props}
      heading={t("Favorites in Plex")}
      setting="me-favourites-playlist"
      line={line}
    />
  );
}
