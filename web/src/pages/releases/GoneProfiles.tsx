import {
  Alert,
  AlertDescription,
  AlertTitle,
  Button,
  SearchSelect,
} from "@braedonsaunders/appkit-ui";
import { useState } from "react";
import { ErrorPanel } from "../../components/feedback";
import { t } from "../../i18n";
import { searchSelectLabels } from "../../i18n/appkit-labels";
import { keptUseCount, keptUseLabel, type KeptProfileUse } from "../../lib/keptProfiles";
import { withProfileRenamed } from "../../lib/qualityRules";
import type { Quality } from "./useQuality";

/** Kept titles have a profile that is not there any more: which one do they get? */
export function GoneProfile({
  use,
  quality,
  commit,
}: {
  use: KeptProfileUse;
  quality: Quality;
  commit: (next: Quality, message: string) => Promise<void>;
}) {
  const [to, setTo] = useState("");
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const choose = async () => {
    setSaving(true);
    setError(null);
    try {
      await commit(withProfileRenamed(quality, use.name, to), t("Profile saved"));
    } catch (e) {
      setError(e);
    } finally {
      setSaving(false);
    }
  };
  return (
    <Alert variant="warning" className="mb-4">
      <AlertTitle className="break-words">
        {t("The profile {name} is not there any more", { name: use.name })}
      </AlertTitle>
      <AlertDescription>
        <p>
          {t(
            "Used by: {uses}. They keep their copies, but nothing is looked for until you choose another profile for them.",
            { uses: keptUseLabel(keptUseCount(use)) },
          )}
        </p>
        <div className="mt-3 flex flex-wrap items-center gap-2">
          <div className="w-full max-w-full sm:w-64">
            <SearchSelect
              {...searchSelectLabels()}
              value={to}
              onChange={setTo}
              options={(quality.profiles ?? []).map((p) => ({ value: p.name, label: p.name }))}
              ariaLabel={t("Use instead of {name}", { name: use.name })}
            />
          </div>
          <Button
            size="sm"
            variant="outline"
            className="max-md:min-h-10"
            disabled={saving || !to}
            onClick={() => void choose()}
          >
            {t("Use this profile")}
          </Button>
        </div>
        {error ? <ErrorPanel error={error} /> : null}
      </AlertDescription>
    </Alert>
  );
}
