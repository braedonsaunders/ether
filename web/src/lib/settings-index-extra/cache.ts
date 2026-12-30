import { t } from "../../i18n";
import type { SettingHit } from "../settings-index";

/** Cache rows the built-in index does not list. The policy drawer's rows are not reachable by URL, so they are left out. */
export function rows(): SettingHit[] {
  const cache = t("Cache");
  return [
    {
      key: "library-cache-total",
      title: t("Space used"),
      where: `${cache} › ${t("Libraries")}`,
      href: "/cache/libraries",
    },
    {
      key: "search-releases",
      title: t("Search releases"),
      where: `${cache} › ${t("Releases")}`,
      href: "/cache/releases",
    },
    {
      key: "artwork-budget",
      title: t("Artwork budget"),
      where: `${cache} › ${t("Artwork")}`,
      href: "/cache/artwork",
    },
  ];
}
