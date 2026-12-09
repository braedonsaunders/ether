import { Button, toast } from "@braedonsaunders/appkit-ui";
import { useState } from "react";
import { Drawer } from "../../../components/Drawer";
import { ErrorPanel, LoadingRows } from "../../../components/feedback";
import { TitleSearch } from "../../../components/pickers";
import { t } from "../../../i18n";
import { apiFetch } from "../../../lib/api";

export type PickableLibrary = { id: number; name: string; mediaType: string };

export function pickableLibraries(signal: AbortSignal) {
  return apiFetch<PickableLibrary[]>("/libraries/pickable", { signal });
}

export function LibraryPicks({
  target,
  titleKey,
  choices,
  onClose,
  onAdded,
}: {
  target?: PickableLibrary;
  titleKey?: string;
  choices?: PickableLibrary[];
  onClose: () => void;
  onAdded: () => void;
}) {
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [added, setAdded] = useState(new Set<string>());

  async function add(id: number, key: string) {
    setSaving(true);
    setError(null);
    try {
      await apiFetch(`/libraries/${id}/titles/${encodeURIComponent(key)}`, { method: "PUT" });
      setAdded((previous) => new Set(previous).add(key));
      toast.success(t("Added to library"));
      onAdded();
      if (!target) onClose();
    } catch (e) {
      setError(e);
    } finally {
      setSaving(false);
    }
  }

  return (
    <Drawer open title={target?.name ?? t("Add to library")} onClose={() => !saving && onClose()}>
      {target ? (
        <TitleSearch
          type={target.mediaType}
          includeUnbrowsable
          excludeKeys={added}
          action="add"
          disabled={saving}
          onPick={(title) => void add(target.id, title.key)}
        />
      ) : (
        <div className="grid gap-2">
          {choices?.map((library) => (
            <Button
              key={library.id}
              variant="outline"
              className="justify-start"
              disabled={saving}
              onClick={() => titleKey && void add(library.id, titleKey)}
            >
              {library.name}
            </Button>
          ))}
        </div>
      )}
      {saving ? <LoadingRows /> : null}
      {error ? <ErrorPanel error={error} /> : null}
    </Drawer>
  );
}
