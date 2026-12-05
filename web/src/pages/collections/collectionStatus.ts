import { formatNumber } from "../../lib/format";
import type { CollectionPreview, CollectionSpec, TitleCard } from "../../lib/contract";
import { t } from "../../i18n";

export function collectionStatus(spec: CollectionSpec, count = spec.itemCount): string {
  if (spec.updates === "viewer") return t("Changes for each viewer");
  if (spec.updates === "live") return t("Updated live");
  return count === undefined
    ? t("Not built yet")
    : t("{count} in last build", { count: formatNumber(count) });
}

export function previewCount({ total, matchedTotal, items }: CollectionPreview): string {
  const shown = t("{count} shown", { count: formatNumber(items.length) });
  const match = t("{count} match", { count: formatNumber(matchedTotal ?? total) });
  const kept =
    total === items.length || total === (matchedTotal ?? total)
      ? ""
      : t("{count} in collection", { count: formatNumber(total) });
  return [shown, kept, match].filter(Boolean).join(" · ");
}

export function previewScores(item: TitleCard): string {
  return [
    item.rating == null ? "" : t("Rating {rating}/10", { rating: formatNumber(item.rating, 1) }),
    item.voteCount == null ? "" : t("Votes {count}", { count: formatNumber(item.voteCount) }),
    item.popularity == null
      ? ""
      : t("Popularity {score}", { score: formatNumber(item.popularity) }),
  ]
    .filter(Boolean)
    .join(" · ");
}
