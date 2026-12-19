import { Button, Input, Textarea } from "@braedonsaunders/appkit-ui";
import { useEffect, useId, useRef, useState } from "react";
import { Drawer } from "../../../components/Drawer";
import { t } from "../../../i18n";
import { apiFetch } from "../../../lib/api";
import {
  applyPresetById,
  applyStyleOverride,
  snapshotAsStyleOverride,
  type Overlays,
  type StyleOverride,
} from "../model";

export type DesignImportFormat = "ether" | "kometa";

type ImportResult = {
  design: StyleOverride;
  ratingSources: string[] | null;
  imported?: string[];
  skipped?: string[];
  adjusted?: string[];
};

export function downloadStudioDesign(settings: Overlays, name: string) {
  const { canvas, ...design } = snapshotAsStyleOverride(settings);
  const { elements = [], ...layout } = canvas ?? {};
  const file = {
    name,
    schemaVersion: 1,
    elements,
    design: { ...design, canvas: layout },
    ratingSources: settings.ratingSources,
  };
  const url = URL.createObjectURL(
    new Blob([JSON.stringify(file, null, 2)], {
      type: "application/json",
    }),
  );
  const link = document.createElement("a");
  link.href = url;
  link.download = "ether-poster-preset.json";
  document.body.appendChild(link);
  link.click();
  link.remove();
  window.setTimeout(() => URL.revokeObjectURL(url), 1000);
}

export function importStudioDraft(
  settings: Overlays,
  format: DesignImportFormat,
  result: ImportResult,
): Overlays {
  if (format === "ether") {
    const preset = { id: "imported", name: "", description: "", override: result.design };
    return {
      ...applyPresetById(settings, preset.id, [preset]),
      ratingSources: result.ratingSources,
    };
  }
  const current = settings.canvas;
  const imported = result.design.canvas;
  return {
    ...applyStyleOverride(settings, {
      ...result.design,
      canvas: { ...current, ...imported, objects: { ...current?.objects, ...imported?.objects } },
    }),
    ratingSources: result.ratingSources?.length
      ? [...new Set([...(settings.ratingSources ?? []), ...result.ratingSources])]
      : settings.ratingSources,
  };
}

export function DesignImportDrawer({
  format,
  onClose,
  onApply,
}: {
  format: DesignImportFormat;
  onClose: () => void;
  onApply: (result: ImportResult) => void;
}) {
  const kometa = format === "kometa";
  const fileID = useId();
  const yamlID = useId();
  const request = useRef<AbortController | null>(null);
  const [file, setFile] = useState<File>();
  const [yaml, setYAML] = useState("");
  const [result, setResult] = useState<ImportResult>();
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  useEffect(() => () => request.current?.abort(), []);

  async function review() {
    const controller = new AbortController();
    request.current?.abort();
    request.current = controller;
    setBusy(true);
    setResult(undefined);
    setError("");
    try {
      if (file && file.size > 256 * 1024) {
        setError(t("This file is too large."));
        return;
      }
      const body = file ? await file.text() : yaml;
      if (controller.signal.aborted) return;
      const parsed = await apiFetch<ImportResult>(`/discovery/overlays/import/${format}`, {
        method: "POST",
        headers: { "Content-Type": "text/plain; charset=utf-8" },
        body,
        signal: controller.signal,
      });
      if (!controller.signal.aborted) setResult(parsed);
    } catch {
      if (!controller.signal.aborted) {
        setError(
          kometa
            ? t("Could not read the Kometa overlays. Check the YAML and try again.")
            : t("This file is not a supported Ether preset."),
        );
      }
    } finally {
      if (!controller.signal.aborted) setBusy(false);
    }
  }

  return (
    <Drawer
      open
      onClose={onClose}
      size="md"
      title={kometa ? t("Import from Kometa") : t("Import Ether preset")}
    >
      <div className="space-y-4 p-4">
        <div className="space-y-2">
          <label htmlFor={fileID} className="text-sm font-medium">
            {kometa ? t("Choose a YAML file") : t("Choose a preset file")}
          </label>
          <Input
            id={fileID}
            type="file"
            accept={kometa ? ".yaml,.yml" : ".json"}
            disabled={busy}
            onChange={(event) => {
              setFile(event.currentTarget.files?.[0]);
              setResult(undefined);
              setError("");
            }}
          />
        </div>
        {kometa && !file ? (
          <div className="space-y-2">
            <label htmlFor={yamlID} className="text-sm font-medium">
              {t("Or paste Kometa YAML")}
            </label>
            <Textarea
              id={yamlID}
              rows={9}
              value={yaml}
              maxLength={256 * 1024}
              disabled={busy}
              onChange={(event) => {
                setYAML(event.target.value);
                setResult(undefined);
                setError("");
              }}
            />
          </div>
        ) : null}
        {error ? (
          <p role="alert" className="text-sm text-danger">
            {error}
          </p>
        ) : null}
        {result && kometa ? (
          <div className="space-y-2 text-sm" role="status">
            {(result.imported?.length ?? 0) > 0 ? (
              <p>
                {t("Ready to add {overlays}.", { overlays: result.imported?.join(", ") ?? "" })}
              </p>
            ) : (
              <p>{t("No overlays could be added.")}</p>
            )}
            {result.skipped?.length ? (
              <p>
                {t(
                  "Skipped {overlays}. Ether has no matching overlay or the design refers to another file.",
                  { overlays: result.skipped.join(", ") },
                )}
              </p>
            ) : null}
            {result.adjusted?.length ? (
              <p>
                {t("Used the closest Ether settings for {overlays}. Some styles or rules differ.", {
                  overlays: [...new Set(result.adjusted)].join(", "),
                })}
              </p>
            ) : null}
          </div>
        ) : null}
        <div className="flex gap-2">
          <Button
            variant="outline"
            disabled={busy || (!file && !yaml.trim())}
            onClick={() => void review()}
          >
            {busy ? t("Reading file…") : t("Review import")}
          </Button>
          {result && (!kometa || result.imported?.length) ? (
            <Button onClick={() => onApply(result)}>{t("Use design")}</Button>
          ) : null}
        </div>
      </div>
    </Drawer>
  );
}
