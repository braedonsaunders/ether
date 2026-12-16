import { t } from "../../i18n";
import { apiFetch } from "../../lib/api";
import { formatBytes } from "../../lib/format";
import { useAsync } from "../../lib/hooks";

type StorageSizes = {
  bytes: Record<string, number | undefined>;
  total: number;
  partial: boolean;
  database?: Record<string, number | undefined>;
};

export function DataFolderStorage() {
  const { data, loading } = useAsync(
    (signal) => apiFetch<StorageSizes>("/cache/storage", { signal }),
    [],
  );
  const files: [string, string][] = [
    ["database", t("Database")],
    ["journal", t("Database write log")],
    ["search", t("Search files")],
    ["releases", t("Release library")],
    ["artwork", t("Artwork")],
    ["posters", t("Rendered posters")],
    ["metadata", t("Metadata")],
    ["logs", t("Logs")],
    ["backups", t("Backups")],
    ["preloading", t("Preloading")],
    ["cache", t("Disk cache")],
    ["subtitles", t("Subtitles")],
    ["previews", t("Seek previews")],
    ["other", t("Other files")],
  ];
  const database: [string, string][] = [
    ["search", t("Indexer searches")],
    ["probes", t("Saved media checks")],
    ["preloading", t("Preloading")],
    ["availability", t("Release monitoring")],
    ["free", t("Space the database can reuse")],
  ];
  return (
    <section className="space-y-2 border-t border-border pt-4">
      <h3 className="flex justify-between gap-3 text-sm font-semibold">
        {t("Data folder")}
        {data && <span className="tabular-nums">{formatBytes(data.total)}</span>}
      </h3>
      {data ? (
        <>
          {data.partial && (
            <p className="text-xs text-fg-muted">{t("Some sizes could not be read")}</p>
          )}
          <SizeRows labels={files} sizes={data.bytes} assumeEmpty={!data.partial} />
          <details className="text-xs">
            <summary className="cursor-pointer font-medium">
              {t("Database breakdown (estimated)")}
            </summary>
            <SizeRows labels={database} sizes={data.database ?? {}} />
          </details>
        </>
      ) : (
        <p className="text-xs text-fg-muted">{loading ? t("Loading…") : t("Unavailable")}</p>
      )}
    </section>
  );
}

function SizeRows({
  labels,
  sizes,
  assumeEmpty = false,
}: {
  labels: [string, string][];
  sizes: StorageSizes["bytes"];
  assumeEmpty?: boolean;
}) {
  return (
    <dl className="grid grid-cols-[1fr_auto] gap-x-3 gap-y-1 py-1 text-xs">
      {labels.map(([key, label]) => (
        <div key={key} className="contents">
          <dt className="text-fg-muted">{label}</dt>
          <dd className="text-right tabular-nums">
            {sizes[key] === undefined && !assumeEmpty ? "—" : formatBytes(sizes[key] ?? 0)}
          </dd>
        </div>
      ))}
    </dl>
  );
}
