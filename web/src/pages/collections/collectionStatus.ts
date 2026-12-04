import type { CollectionSpec } from "../../lib/contract";
import { t, tn } from "../../i18n";

export function collectionStatus(spec: CollectionSpec, count = spec.itemCount): string {
  if (spec.updates === "viewer") return t("Changes for each viewer");
  if (spec.updates === "live") return t("Updated live");
  return count === undefined ? t("Not built yet") : tn(count, "{count} title", "{count} titles");
}
