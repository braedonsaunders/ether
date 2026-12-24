import { SettingsSection } from "@braedonsaunders/appkit-ui";
import { t } from "../../i18n";
import type { EtherConfig } from "../../lib/types";
import { KeepSources } from "./KeepSources";

/** The settings for kept titles as a whole. */
export function KeepCard({
  config,
  onSaved,
}: {
  config: EtherConfig;
  /** Reads the settings again. */
  onSaved: () => Promise<void>;
}) {
  return (
    <SettingsSection title={t("Kept titles")}>
      <KeepSources config={config} onSaved={onSaved} />
    </SettingsSection>
  );
}
