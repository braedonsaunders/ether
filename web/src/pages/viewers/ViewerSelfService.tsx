import { SettingsSection, Switch, toast } from "@braedonsaunders/appkit-ui";
import { useState } from "react";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { SettingsRow } from "../../components/SettingsRow";
import { t } from "../../i18n";
import { apiFetch, errorMessage } from "../../lib/api";
import { useAsync } from "../../lib/hooks";
import { MySettings } from "../me/MySettings";

type Reply = {
  owner: boolean;
  kid: boolean;
  keys: string[];
  /** The settings this viewer sees on My settings (fewer for Kids). */
  viewerKeys: string[];
  locks: Record<string, boolean>;
  adultLibraries: { id: number; name: string; enabled: boolean }[];
};

function settingLabel(key: string): string {
  switch (key) {
    case "libraries":
      return t("Libraries");
    case "home":
      return t("Home rows");
    case "languages":
      return t("Audio and subtitles");
    case "quality":
      return t("Quality");
    case "rating":
      return t("Content rating limit");
    case "bedtime":
      return t("Bedtime");
    case "blocked":
      return t("Blocked genres and keywords");
    case "livetv":
      return t("Live TV");
    default:
      return t("Hide titles");
  }
}

/**
 * The owner's "Locked by owner" switches for the settings this viewer can
 * change on their My settings page, and the adult libraries the owner
 * turned on for them.
 */
export function ViewerSelfService({ id }: { id: number }) {
  const saved = useAsync(
    (signal) => apiFetch<Reply>(`/viewers/${id}/self-service`, { signal }),
    [id],
  );
  const [busy, setBusy] = useState(false);
  if (saved.error) return <ErrorPanel error={saved.error} onRetry={() => void saved.reload()} />;
  if (saved.loading && !saved.data) return <LoadingRows rows={2} />;
  const data = saved.data;
  if (!data || data.owner) return null;

  const save = async (body: { locks?: Record<string, boolean>; adultLibraries?: number[] }) => {
    setBusy(true);
    try {
      await apiFetch<Reply>(`/viewers/${id}/self-service`, {
        method: "PUT",
        body: JSON.stringify(body),
      });
      await saved.reload();
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <>
      <SettingsSection
        title={t("My settings")}
        description={t(
          "Settings this viewer can change on their own page. Lock one to keep your value; a limit you set locks on its own.",
        )}
      >
        {data.viewerKeys.map((key) => (
          <SettingsRow
            key={key}
            className="max-sm:flex-row max-sm:items-center"
            title={settingLabel(key)}
            description={data.locks[key] ? t("Locked by owner") : undefined}
            control={
              <Switch
                aria-label={t("Lock {setting}", { setting: settingLabel(key) })}
                checked={data.locks[key] === true}
                disabled={busy}
                onChange={(e) => void save({ locks: { [key]: e.target.checked } })}
              />
            }
          />
        ))}
        {!data.kid && data.adultLibraries.length > 0
          ? data.adultLibraries.map((lib) => (
              <SettingsRow
                key={lib.id}
                className="max-sm:flex-row max-sm:items-center"
                title={lib.name}
                description={t("Adult library. Hidden from this viewer until you turn it on.")}
                control={
                  <Switch
                    aria-label={lib.name}
                    checked={lib.enabled}
                    disabled={busy}
                    onChange={(e) => {
                      const ids = data.adultLibraries
                        .filter((l) => (l.id === lib.id ? e.target.checked : l.enabled))
                        .map((l) => l.id);
                      void save({ adultLibraries: ids });
                    }}
                  />
                }
              />
            ))
          : null}
      </SettingsSection>
      <MySettings
        key={data.adultLibraries.map((lib) => `${lib.id}:${lib.enabled}`).join()}
        viewerId={id}
      />
    </>
  );
}
