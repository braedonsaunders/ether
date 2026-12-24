import {
  Alert,
  AlertDescription,
  Input,
  SearchSelect,
  SettingsSection,
} from "@braedonsaunders/appkit-ui";
import { NumberInput } from "../../components/fields";
import { SettingsRow } from "../../components/SettingsRow";
import { t } from "../../i18n";
import { searchSelectLabels } from "../../i18n/appkit-labels";
import { upgradeTarget, withUpgrade } from "../../lib/profileUpgrade";
import type { ProfileUpgrade, QualityProfile } from "../../lib/types";
import { BoolRow, type Errors } from "../sources/form";

/**
 * How far the copies of kept titles get better. A setting that nobody touches stays as it
 * is, also one that is absent or that Ether cannot judge by.
 */
export function QualityUpgradeSection({
  draft,
  patch,
  errors,
}: {
  draft: QualityProfile;
  patch: (p: Partial<QualityProfile>) => void;
  errors: Errors;
}) {
  const { allowed = true, untilScore, minScoreGain = 1 } = draft.upgrade ?? {};
  const target = upgradeTarget(draft);
  const set = <K extends keyof ProfileUpgrade>(part: K, value: ProfileUpgrade[K]) =>
    patch(withUpgrade(draft, part, value));
  const said = (part: keyof ProfileUpgrade, help: string) => {
    const error = errors[`upgrade.${part}`];
    return error ? (
      <span className="text-danger" role="alert">
        {error}
      </span>
    ) : (
      help
    );
  };
  return (
    <SettingsSection
      title={t("Better copies for kept titles")}
      description={t("When Ether replaces the copy of a kept title. Playing does not use this.")}
    >
      {draft.import && !draft.import.noSync ? (
        <p className="px-4 py-3 text-sm text-fg-muted sm:px-5">
          {t("A sync sets these again, except that off stays off.")}
        </p>
      ) : null}
      <BoolRow
        setting="profile-upgrade"
        label={t("Replace kept copies with better ones")}
        value={allowed}
        onChange={(on) => set("allowed", on ? undefined : false)}
      />
      {allowed ? (
        <>
          <SettingsRow
            setting="profile-upgrade-quality"
            title={t("Stop at quality")}
            description={said("untilQuality", t("From this quality on, no higher one is wanted."))}
            control={
              <div className="w-full max-w-full sm:w-64">
                <SearchSelect
                  {...searchSelectLabels()}
                  ariaLabel={t("Stop at quality")}
                  invalid={!!errors["upgrade.untilQuality"]}
                  value={target.value}
                  options={target.options}
                  onChange={(value) => set("untilQuality", value || undefined)}
                />
              </div>
            }
          />
          {target.problem ? (
            <div className="px-4 py-4 sm:px-5">
              <Alert variant="warning" role="status">
                <AlertDescription>
                  {target.problem === "unknown"
                    ? t(
                        "This quality is not in the list above, or it is over the highest allowed resolution. No copy is replaced until you choose another one.",
                      )
                    : t(
                        "Every quality in the list is over the highest allowed resolution, so no copy is replaced.",
                      )}
                </AlertDescription>
              </Alert>
            </div>
          ) : null}
          <SettingsRow
            setting="profile-upgrade-score"
            title={t("Go on until score")}
            description={said(
              "untilScore",
              t(
                "Keep looking for a better score until this one is reached. Empty: only while a better quality is wanted.",
              ),
            )}
            control={
              <Input
                aria-label={t("Go on until score")}
                aria-invalid={errors["upgrade.untilScore"] ? true : undefined}
                type="number"
                step={1}
                className="w-28 tabular-nums"
                value={untilScore ?? ""}
                onChange={(e) => {
                  const score = Math.trunc(e.currentTarget.valueAsNumber);
                  set("untilScore", Number.isFinite(score) ? score : undefined);
                }}
              />
            }
          />
          <SettingsRow
            setting="profile-upgrade-gain"
            title={t("Smallest gain")}
            description={said("minScoreGain", t("By how much a score has to be higher."))}
            control={
              <NumberInput
                aria-label={t("Smallest gain")}
                aria-invalid={errors["upgrade.minScoreGain"] ? true : undefined}
                min={1}
                step={1}
                className="w-28"
                value={Math.max(1, minScoreGain)}
                onChange={(gain) => {
                  const whole = Math.trunc(gain);
                  set("minScoreGain", whole > 1 ? whole : undefined);
                }}
              />
            }
          />
        </>
      ) : null}
    </SettingsSection>
  );
}
