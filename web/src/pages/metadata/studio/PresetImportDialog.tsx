import { Button } from "@braedonsaunders/appkit-ui";
import { useState } from "react";
import { Drawer } from "../../../components/Drawer";
import { t } from "../../../i18n";
import { importEtherPreset, type ImportCandidate } from "./presetTransfer";

type Props = {
  kind: "kometa" | "ether";
  onClose: () => void;
  onPreview: (candidate: ImportCandidate) => void;
};

export function PresetImportDialog({ kind, onClose, onPreview }: Props) {
  const kometa = kind === "kometa";
  const [source, setSource] = useState("");
  const [files, setFiles] = useState<File[]>([]);
  const [results, setResults] = useState<ImportCandidate[]>([]);
  const [index, setIndex] = useState(0);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const selected = results[index];
  const usable = selected?.report.some((row) => row.status !== "skipped");
  const check = async () => {
    setBusy(true);
    setError("");
    try {
      if (
        files.length > 100 ||
        files.some((f) => f.size > 1_000_000) ||
        files.reduce((sum, f) => sum + f.size, 0) > 5_000_000
      ) {
        throw new Error(t("Choose up to 100 files, 1 MB each and 5 MB total."));
      }
      if (new Set(files.map((f) => f.name)).size !== files.length)
        throw new Error(t("Choose files with unique names."));
      const uploads = Object.fromEntries(
        await Promise.all(files.map(async (f) => [f.name, await f.text()] as const)),
      );
      const main = files.find((f) => /^config\.ya?ml$/i.test(f.name)) ?? files[0];
      const input = source.trim() ? source : main ? uploads[main.name]! : "";
      if (main && !source.trim()) delete uploads[main.name];
      const candidates = kometa
        ? (await import("./kometa")).importKometa(input, uploads)
        : [importEtherPreset(input)];
      if (!candidates.length) throw new Error(t("No overlay definitions found."));
      setResults(candidates);
      setIndex(0);
    } catch (e) {
      setError(e instanceof Error ? e.message : t("Unable to read preset."));
    } finally {
      setBusy(false);
    }
  };
  return (
    <Drawer
      open
      onClose={onClose}
      title={kometa ? t("Import from Kometa") : t("Import Ether preset")}
      size="md"
      footer={
        <div className="flex w-full justify-end gap-2">
          {selected ? (
            <>
              <Button variant="outline" onClick={() => setResults([])}>
                {t("Back")}
              </Button>
              <Button disabled={!usable} onClick={() => onPreview(selected)}>
                {t("Preview in studio")}
              </Button>
            </>
          ) : (
            <>
              <Button variant="outline" onClick={onClose}>
                {t("Cancel")}
              </Button>
              <Button disabled={busy || (!files.length && !source.trim())} onClick={check}>
                {t("Check import")}
              </Button>
            </>
          )}
        </div>
      }
    >
      <div className="space-y-4 text-sm">
        {!selected ? (
          <>
            <p className="text-muted-foreground">
              {kometa
                ? t(
                    "Choose config.yml and any referenced overlay files, or paste YAML. Pasted YAML takes priority, then config.yml, then the first file. Files are read locally in this browser.",
                  )
                : t("Choose an exported Ether poster preset or paste its JSON.")}
            </p>
            <label className="block space-y-2">
              <span>{kometa ? t("YAML files") : t("JSON file")}</span>
              <input
                className="block w-full file:mr-2 file:rounded-md file:border file:border-border file:px-3 file:py-2"
                type="file"
                disabled={busy}
                multiple={kometa}
                accept={kometa ? ".yaml,.yml" : ".json"}
                onChange={(e) => {
                  setFiles(Array.from(e.currentTarget.files ?? []));
                  setError("");
                }}
              />
            </label>
            {files.length > 0 && (
              <div className="break-words text-xs text-muted-foreground">
                {files.map((f) => f.name).join(", ")}
              </div>
            )}
            <label className="block space-y-2">
              <span>{kometa ? t("Paste YAML") : t("Paste JSON")}</span>
              <textarea
                className="block w-full rounded-md border border-border bg-transparent p-3 font-mono text-xs"
                rows={10}
                spellCheck={false}
                autoComplete="off"
                disabled={busy}
                maxLength={1000000}
                value={source}
                onChange={(e) => {
                  setSource(e.target.value);
                  setError("");
                }}
              />
            </label>
            {error && (
              <p role="alert" className="text-destructive">
                {error}
              </p>
            )}
          </>
        ) : (
          <>
            {results.length > 1 ? (
              <label className="block space-y-2">
                <span>{t("Source library")}</span>
                <select
                  className="block w-full rounded-md border border-border bg-background p-2"
                  value={index}
                  onChange={(e) => setIndex(Number(e.target.value))}
                >
                  {results.map((item, i) => (
                    <option key={i} value={i}>
                      {item.name}
                    </option>
                  ))}
                </select>
              </label>
            ) : (
              <h3 className="font-medium">{selected.name}</h3>
            )}
            <ul className="divide-y divide-border">
              {selected.report.map((row, i) => (
                <li key={i} className="space-y-1 py-3">
                  <div className="flex justify-between gap-2 font-medium">
                    <span className="break-all">{row.name}</span>
                    <span>
                      {row.status === "supported"
                        ? t("Supported")
                        : row.status === "partial"
                          ? t("Partial")
                          : t("Skipped")}
                    </span>
                  </div>
                  <p className="text-muted-foreground">{row.detail}</p>
                </li>
              ))}
            </ul>
            <p>
              {usable
                ? t(
                    "Preview replaces the default design in your draft. You can undo it or save it as a preset. Library rules stay unchanged.",
                  )
                : t("No compatible overlays to preview.")}
            </p>
          </>
        )}
      </div>
    </Drawer>
  );
}
