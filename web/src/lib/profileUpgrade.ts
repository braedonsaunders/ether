import { t } from "../i18n";
import { allQualities, itemName, qualityName } from "./qualityRanking";
import type { ProfileUpgrade, QualityItem, QualityProfile } from "./types";

/** The profile's upgrade settings with one changed; undefined takes it out, so it has its default. */
export function withUpgrade<K extends keyof ProfileUpgrade>(
  profile: QualityProfile,
  part: K,
  value: ProfileUpgrade[K],
): Pick<QualityProfile, "upgrade"> {
  const next: ProfileUpgrade = { ...profile.upgrade, [part]: value };
  if (value === undefined) delete next[part];
  return { upgrade: Object.keys(next).length ? next : undefined };
}

const heightOf = (quality: string) => Number(quality.split("-")[1]) || 0;

/** The quality that stands for a row: the first of the highest resolution the profile lets in. */
export function standsFor(item: QualityItem, maxHeight: number): string | undefined {
  const allowed = item.qualities.filter((q) => {
    const height = heightOf(q);
    return height > 0 && (maxHeight <= 0 || height <= maxHeight);
  });
  const best = Math.max(...allowed.map(heightOf));
  return allowed.find((q) => heightOf(q) === best);
}

export interface UpgradeTarget {
  /** What the profile says, "" for the best that it takes. */
  value: string;
  options: { value: string; label: string }[];
  /** Nobody can judge by it, so the server replaces nothing (resolver.upgradeUntil). */
  problem: "unknown" | "none" | null;
}

/** The qualities at which upgrades of a profile can stop: a row of its order each. */
export function upgradeTarget(profile: QualityProfile): UpgradeTarget {
  const order = profile.qualityOrder ?? [];
  const value = profile.upgrade?.untilQuality ?? "";
  const options: UpgradeTarget["options"] = [];
  let known = value === "";
  for (const item of order) {
    const stands = standsFor(item, profile.maxHeight);
    if (!stands) continue;
    const mine: boolean = !known && item.qualities.includes(value);
    known ||= mine;
    options.push({ value: mine ? value : stands, label: itemName(item) || qualityName(stands) });
  }
  const best = options[0];
  options.unshift({
    value: "",
    label: best
      ? t("Best in the list ({quality})", { quality: best.label })
      : t("Highest allowed resolution"),
  });
  if (!known) {
    const label = allQualities(true).includes(value)
      ? qualityName(value)
      : value.replace(/^unknown:/, "");
    options.push({ value, label });
  }
  return { value, options, problem: !known ? "unknown" : order.length && !best ? "none" : null };
}
