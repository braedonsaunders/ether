import { SettingsSection } from "@braedonsaunders/appkit-ui";
import { SourceChoice, useSourceRows } from "../../components/keep/SourceChoice";
import { t } from "../../i18n";
import type { QualityProfile } from "../../lib/types";

/** Where the releases of a quality profile may come from. */
export function ProfileSources({
  draft,
  patch,
}: {
  draft: QualityProfile;
  patch: (part: Partial<QualityProfile>) => void;
}) {
  const rows = useSourceRows();
  return (
    <SettingsSection
      title={t("Where releases come from")}
      description={t(
        "For everything that uses this profile, playing included. What is left out is not asked at all. Copies that are there already still play.",
      )}
    >
      <SourceChoice
        id="profile-sources"
        title={t("May come from")}
        description={null}
        everything={{ kinds: t("Debrid and Usenet"), indexers: t("All") }}
        value={draft.sources}
        rows={rows.data}
        error={rows.error}
        onRetry={() => void rows.reload()}
        onChange={(sources) => patch({ sources })}
      />
    </SettingsSection>
  );
}
