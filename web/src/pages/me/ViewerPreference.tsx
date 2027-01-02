import { Switch, SettingsSection } from "@braedonsaunders/appkit-ui";
import { useEffect, useState } from "react";
import { SettingsRow } from "../../components/SettingsRow";
import { t } from "../../i18n";

export type PreferenceProps = {
  load: () => Promise<{ enabled: boolean }>;
  save: (enabled: boolean) => Promise<unknown>;
  /** The owner sets it for a viewer in the console: the line is not "my". */
  owner?: boolean;
};
export function ViewerPreference({
  load,
  save,
  heading,
  setting,
  line,
  description,
}: PreferenceProps & { heading: string; setting: string; line: string; description?: string }) {
  const [enabled, setEnabled] = useState<boolean>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState(false);
  useEffect(() => {
    let active = true;
    void load()
      .then((v) => {
        if (active) setEnabled(v.enabled);
      })
      .catch(() => {
        if (active) setError(true);
      });
    return () => {
      active = false;
    };
  }, [load]);
  async function change() {
    if (enabled === undefined) return;
    setBusy(true);
    setError(false);
    try {
      await save(!enabled);
      setEnabled(!enabled);
    } catch {
      setError(true);
    } finally {
      setBusy(false);
    }
  }
  return (
    <SettingsSection title={heading}>
      <SettingsRow
        setting={setting}
        description={description}
        title={line}
        control={
          <Switch
            aria-label={line}
            checked={enabled ?? false}
            disabled={enabled === undefined || busy}
            onChange={() => void change()}
          />
        }
      />
      {error && <p role="alert">{t("The request could not be completed. Try again.")}</p>}
    </SettingsSection>
  );
}
