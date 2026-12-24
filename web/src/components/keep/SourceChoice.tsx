import { Badge, Checkbox } from "@braedonsaunders/appkit-ui";
import type { ReactNode } from "react";
import { t } from "../../i18n";
import { api } from "../../lib/api";
import { useAsync } from "../../lib/hooks";
import {
  nobodyLeft,
  sourceRows,
  sourcesIncomplete,
  type SourceRow,
} from "../../lib/releaseSources";
import type { ReleaseSources } from "../../lib/types";
import { ErrorPanel } from "../feedback";
import { Segmented } from "../fields";
import { SettingsRow } from "../SettingsRow";

/** Every indexer, add-on and plugin that can be chosen. */
export function useSourceRows() {
  return useAsync(async (signal) => {
    const [config, order] = await Promise.all([api.getConfig(), api.indexerOrder(signal)]);
    return sourceRows(config.indexers, order.plugins);
  }, []);
}

/** A choice that leaves nothing out is none. */
const tidy = (s: ReleaseSources): ReleaseSources | undefined =>
  s.from || s.indexers ? s : undefined;

/**
 * Where releases may come from: debrid, Usenet or both, and from which indexers.
 * "Only these" with none chosen is not to be saved (sourcesIncomplete).
 */
export function SourceChoice({
  id,
  title,
  description,
  everything,
  value,
  rows,
  error,
  onRetry,
  disabled,
  onChange,
}: {
  /** The setting ids of its two rows begin with it. */
  id: string;
  title: string;
  description: ReactNode;
  /** What it is called to leave nothing out, of the kinds and of the indexers. */
  everything: { kinds: string; indexers: string };
  value: ReleaseSources | null | undefined;
  rows: SourceRow[] | undefined;
  /** Why the indexers are not known. */
  error?: unknown;
  onRetry: () => void;
  disabled?: boolean;
  onChange: (next: ReleaseSources | undefined) => void;
}) {
  const now = value ?? {};
  const change = (part: ReleaseSources) => onChange(tidy({ ...now, ...part }));
  const ids = now.indexers;
  const nobody = rows ? nobodyLeft(rows, value) : null;
  const gone = rows ? (ids ?? []).filter((one) => !rows.some((row) => row.id === one)) : [];
  const toggle = (one: string, on: boolean) =>
    change({ indexers: on ? [...(ids ?? []), one] : (ids ?? []).filter((other) => other !== one) });
  return (
    <>
      <SettingsRow
        setting={`${id}-from`}
        title={title}
        description={description}
        control={
          <Segmented
            ariaLabel={title}
            size="sm"
            value={now.from ?? ""}
            onChange={(from) => change({ from: from || undefined })}
            options={[
              { value: "", label: everything.kinds, disabled },
              { value: "debrid", label: t("Only debrid"), disabled },
              { value: "usenet", label: t("Only Usenet"), disabled },
            ]}
          />
        }
      />
      <SettingsRow
        setting={`${id}-indexers`}
        title={t("Indexers")}
        control={
          <Segmented
            ariaLabel={`${title}: ${t("Indexers")}`}
            size="sm"
            value={ids ? "some" : ""}
            onChange={(some) => change({ indexers: some ? [] : undefined })}
            options={[
              { value: "", label: everything.indexers, disabled },
              { value: "some", label: t("Only these"), disabled: disabled || !rows },
            ]}
          />
        }
      />
      {ids && rows ? (
        <fieldset className="px-4 py-2 sm:px-5" disabled={disabled}>
          <legend className="sr-only">{t("Indexers")}</legend>
          <ul>
            {rows.map((row) => (
              <li key={row.id}>
                <Choice row={row} checked={ids.includes(row.id)} onChange={toggle} />
              </li>
            ))}
            {gone.map((one) => (
              <li key={one}>
                <label className="flex min-h-10 items-center gap-3 text-sm">
                  <Checkbox checked onChange={() => toggle(one, false)} />
                  <span className="min-w-0 break-words text-fg-muted">
                    {t("An indexer that is not there any more ({id})", { id: one })}
                  </span>
                </label>
              </li>
            ))}
          </ul>
        </fieldset>
      ) : null}
      {error ? (
        <div className="px-4 py-3 sm:px-5">
          <ErrorPanel error={error} onRetry={onRetry} />
        </div>
      ) : null}
      {sourcesIncomplete(value) ? <Note>{t("Choose at least one indexer.")}</Note> : null}
      {nobody ? <Note>{nobody}</Note> : null}
    </>
  );
}

/** Said beside the setting at once, not only when it is saved. */
export function Note({ children }: { children: ReactNode }) {
  return (
    <p role="status" className="px-4 py-3 text-sm text-warning sm:px-5">
      {children}
    </p>
  );
}

function Choice({
  row,
  checked,
  onChange,
}: {
  row: SourceRow;
  checked: boolean;
  onChange: (id: string, on: boolean) => void;
}) {
  const kinds = { usenet: t("Usenet"), torrent: t("Torrent"), addon: t("Add-on") };
  return (
    <label className="flex min-h-10 flex-wrap items-center gap-x-3 gap-y-1 py-1 text-sm">
      <Checkbox checked={checked} onChange={(e) => onChange(row.id, e.currentTarget.checked)} />
      <span className="min-w-0 break-words text-fg">{row.name}</span>
      <Badge variant="outline">{kinds[row.kind]}</Badge>
      {row.onlyChosen ? <Badge variant="outline">{t("Only where it is chosen")}</Badge> : null}
      {row.enabled ? null : <Badge variant="secondary">{t("Disabled")}</Badge>}
    </label>
  );
}
