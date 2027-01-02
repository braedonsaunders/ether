import {
  Alert,
  AlertDescription,
  Button,
  SearchSelect,
  Select,
  SettingsSection,
  Spinner,
  toast,
} from "@braedonsaunders/appkit-ui";
import { Download } from "lucide-react";
import { useCallback, useEffect, useRef, useState, type ReactNode } from "react";
import { ErrorPanel } from "../../components/feedback";
import { PasswordInput } from "../../components/fields";
import { Section } from "../../components/layout";
import { SettingsRow } from "../../components/SettingsRow";
import { localized, t, tn } from "../../i18n";
import { searchSelectLabels } from "../../i18n/appkit-labels";
import {
  apiBlob,
  apiFetch,
  ApiError,
  API_BASE,
  errorMessage,
  getToken,
  SESSION_HEADER,
} from "../../lib/api";
import { formatNumber } from "../../lib/format";
import { useAsync } from "../../lib/hooks";
import { listPlexServers } from "../../lib/plex-servers";
import { base, failure, FilePick, post, saveBlob, useBusy } from "../settings/adoption";

// Both tools always act on the viewer whose profile is open.
export function ViewerImports({ viewer, username }: { viewer: number; username: string }) {
  return (
    <div className="space-y-6">
      <PlexImport key={`plex-${viewer}`} viewer={viewer} username={username} />
      <CsvTools key={`csv-${viewer}`} viewer={viewer} />
    </div>
  );
}

type Plan = {
  id: string;
  imported: boolean;
  items: { title: string; key: number; views: number; rating: number; offsetMs: number }[];
  lists: {
    name: string;
    kind: string;
    keys: number[];
    unmatched?: number;
    clear?: boolean;
  }[];
  warnings: string[];
};
type PreviewStatus = {
  id: string;
  status: "running" | "done" | "error" | "cancelled";
  progress?: { scanned?: number };
  error?: string;
  plan?: Plan;
};
type ImportStatus = {
  id: string;
  status: "running" | "done" | "error";
  done: number;
  total: number;
  plan?: Plan;
};
type Jobs = { preview?: PreviewStatus; import?: ImportStatus };
async function download(path: string, name: string) {
  saveBlob(await apiBlob(API_BASE + base + path), name);
}

async function upload(
  path: string,
  file: File,
  contentType: string,
  headers: Record<string, string> = {},
) {
  const res = await fetch(API_BASE + base + path, {
    method: "POST",
    body: file,
    headers: {
      ...headers,
      [SESSION_HEADER]: getToken(),
      "X-Ether-Request": "1",
      "Content-Type": contentType,
    },
  });
  if (!res.ok) throw await failure(res);
  return (await res.json()) as unknown;
}

/** Step two of every import: what will change, and the explicit import action. */
function ImportReview({
  id,
  plan,
  busy,
  job,
  onImport,
}: {
  id: string;
  plan: Plan;
  busy: boolean;
  job: ImportStatus | null;
  onImport: () => void;
}) {
  const importing = job?.status === "running";
  const listNotices = plan.lists.flatMap(({ name, unmatched, clear }) => {
    if (unmatched)
      return [
        t("{name} was skipped ({count} titles without a match).", { name, count: unmatched }),
      ];
    if (clear && !plan.imported) return [t("Import will remove all titles from {name}.", { name })];
    return [];
  });
  const warnings = [...listNotices, ...plan.warnings];
  const listCount = plan.lists.filter((list) => !list.unmatched).length;
  return (
    <Section
      id={id}
      title={plan.imported ? t("Imported") : t("Review import")}
      description={`${tn(plan.items.length, "{count} watch record", "{count} watch records")} · ${tn(
        listCount,
        "{count} playlist or collection",
        "{count} playlists and collections",
      )}`}
      footer={
        <div className="flex flex-wrap items-center justify-end gap-3">
          {importing ? (
            <span className="flex items-center gap-2 text-sm text-fg-muted">
              <Spinner size={14} label={t("Importing…")} />
              {job.total > 0
                ? t("Importing… {done} of {total} titles", {
                    done: formatNumber(job.done),
                    total: formatNumber(job.total),
                  })
                : t("Importing…")}
            </span>
          ) : job?.status === "error" ? (
            <span role="alert" className="text-sm text-danger">
              {t("The import didn't finish. Try again.")}
            </span>
          ) : null}
          <Button size="sm" disabled={busy || importing || plan.imported} onClick={onImport}>
            {plan.imported ? t("Import complete") : t("Import reviewed records")}
          </Button>
        </div>
      }
    >
      {warnings.length > 0 ? (
        <ul className="list-disc space-y-1 pl-5 text-sm text-warning md:max-h-52 md:overflow-auto">
          {warnings.map((w, i) => (
            <li key={i}>{w}</li>
          ))}
        </ul>
      ) : null}
      {plan.items.length ? (
        <ul className="space-y-0.5 text-sm md:max-h-64 md:overflow-auto">
          {plan.items.map((it, i) => (
            <li key={i}>
              {it.title} · {tn(it.views, "{count} watch", "{count} watches")} ·{" "}
              {t("rating {rating}", { rating: it.rating || "—" })}
              {it.offsetMs > 0
                ? ` · ${t("resume at {minutes} min", { minutes: Math.floor(it.offsetMs / 60000) })}`
                : ""}
            </li>
          ))}
        </ul>
      ) : (
        <p className="text-sm text-fg-muted">{t("Nothing matched.")}</p>
      )}
    </Section>
  );
}

/** The reviewed plan and its import, which Ether runs behind the page. */
function useImportPlan(
  reviewId: string,
  viewer: number,
  source: "plex" | "csv",
  onPreview?: (preview: PreviewStatus) => void,
) {
  const [plan, showPlan] = useState<Plan | null>(null);
  const [job, setJob] = useState<ImportStatus | null>(null);
  const { busy, run } = useBusy();
  // Set once the owner does something here, so a late answer about earlier
  // work does not replace it.
  const touched = useRef(false);
  const setPlan = useCallback((next: Plan | null) => {
    touched.current = true;
    setJob(null);
    showPlan(next);
  }, []);
  const show = (next: ImportStatus) => {
    // Only the node doing the import knows how far it is. Keep the last count
    // when another one answers.
    setJob((last) =>
      next.status === "running" && !next.total && last?.id === next.id
        ? { ...next, done: last.done, total: last.total }
        : next,
    );
    if (next.plan) showPlan(next.plan);
  };
  // Ask once what is already under way, for a reloaded or reopened page.
  useEffect(() => {
    if (!viewer) return;
    let open = true;
    void apiFetch<Jobs | null>(`${base}/migration/jobs?viewer=${viewer}&source=${source}`)
      .then((jobs) => {
        if (!open || touched.current) return;
        if (jobs?.import) show(jobs.import);
        else if (jobs?.preview) onPreview?.(jobs.preview);
      })
      .catch(() => {});
    return () => {
      open = false;
    };
  }, [viewer, source]);
  useEffect(() => {
    if (job?.status !== "running") return;
    let open = true;
    const timer = setTimeout(() => {
      void apiFetch<ImportStatus>(`${base}/migration/import/${job.id}`)
        .then((next) => {
          if (!open) return;
          show(next);
          if (next.status === "done") toast.success(t("Import complete"));
        })
        .catch((e) => {
          // The preview has been cleared away. Other errors may pass.
          if (!open) return;
          const gone = e instanceof ApiError && e.status === 404;
          setJob(gone ? { ...job, status: "error" } : { ...job });
        });
    }, 1000);
    return () => {
      open = false;
      clearTimeout(timer);
    };
  }, [job]);
  const planID = plan?.id;
  const imported = plan?.imported;
  useEffect(() => {
    if (planID)
      document.getElementById(reviewId)?.scrollIntoView?.({ block: "nearest", behavior: "smooth" });
  }, [planID, imported, reviewId]);
  const review: ReactNode = plan ? (
    <ImportReview
      id={reviewId}
      plan={plan}
      busy={busy}
      job={job}
      onImport={() =>
        void run(async () => {
          touched.current = true;
          const next = await post<ImportStatus>("/migration/import", { id: plan.id });
          show(next);
          if (next.status === "done") toast.success(t("Import complete"));
        })
      }
    />
  ) : null;
  return { setPlan, busy, run, review, importing: job?.status === "running" };
}

function cancelJob(id: string) {
  if (!id) return;
  void post(`/migration/preview/${id}/cancel`).catch(() => {});
}

function PlexImport({ viewer, username }: { viewer: number; username: string }) {
  const servers = useAsync(listPlexServers, []);
  const [serverID, setServerID] = useState("");
  const url = (servers.data ?? []).find((s) => String(s.id) === serverID)?.url ?? "";
  const [token, setToken] = useState("");
  const [scanned, setScanned] = useState<number | null>(null);
  const [previewError, setPreviewError] = useState("");
  const generation = useRef(0);
  const jobID = useRef("");
  const { setPlan, busy, run, review, importing } = useImportPlan(
    "plex-import-review",
    viewer,
    "plex",
    (preview) => {
      if (preview.status === "error") setPreviewError(previewFailure(preview.error));
      else if (preview.status === "done") setPlan(preview.plan ?? null);
      else if (preview.status === "running") {
        setScanned(preview.progress?.scanned ?? 0);
        void run(() => follow(preview.id, ++generation.current));
      }
    },
  );
  const previewFailure = (error?: string) =>
    t("The Plex preview stopped: {error}", { error: error || t("Plex preview failed") });
  /** Watches one preview job until it ends or this page moves on. */
  const follow = async (id: string, mine: number) => {
    jobID.current = id;
    try {
      for (;;) {
        if (generation.current !== mine) return;
        const st = await apiFetch<PreviewStatus>(`${base}/migration/preview/${id}`);
        if (generation.current !== mine) return;
        setScanned(st.progress?.scanned ?? 0);
        if (st.status === "done") {
          if (!st.plan?.id) throw new Error(t("Plex preview failed"));
          setPlan(st.plan);
          setToken("");
          setScanned(null);
          jobID.current = "";
          return;
        }
        if (st.status === "error") throw new Error(previewFailure(st.error));
        if (st.status === "cancelled") {
          setScanned(null);
          jobID.current = "";
          return;
        }
        await new Promise((resolve) => setTimeout(resolve, 400));
      }
    } catch (e) {
      if (generation.current !== mine) return;
      setPreviewError(errorMessage(e));
      setScanned(null);
      jobID.current = "";
      throw e;
    }
  };
  useEffect(
    () => () => {
      generation.current += 1;
      cancelJob(jobID.current);
    },
    [],
  );
  const stopPreview = () => {
    generation.current += 1;
    const id = jobID.current;
    jobID.current = "";
    cancelJob(id);
    setScanned(null);
  };
  const edit = (fn: (v: string) => void) => (v: string) => {
    fn(v);
    setPlan(null);
    setPreviewError("");
    stopPreview();
  };
  return (
    <>
      <SettingsSection
        title={t("One-time Plex import")}
        footer={
          scanned !== null ? (
            <Button size="sm" variant="outline" onClick={stopPreview}>
              {t("Cancel preview")}
            </Button>
          ) : (
            <Button
              size="sm"
              variant="outline"
              disabled={busy || importing || !url || !token || !viewer}
              onClick={() =>
                void run(async () => {
                  setPreviewError("");
                  setPlan(null);
                  setScanned(0);
                  const mine = ++generation.current;
                  const started = await post<PreviewStatus>("/migration/preview", {
                    url,
                    token,
                    viewers: [
                      {
                        localUserId: viewer,
                        name: username,
                      },
                    ],
                  }).catch((e) => {
                    setScanned(null);
                    throw e;
                  });
                  if (generation.current !== mine) {
                    cancelJob(started.id);
                    return;
                  }
                  await follow(started.id, mine);
                })
              }
            >
              {t("Preview import")}
            </Button>
          )
        }
      >
        <SettingsRow
          setting="viewer-import-plex-server"
          stacked
          title={<label htmlFor="plex-import-server">{t("Server")}</label>}
          description={
            !servers.loading && !servers.error && !servers.data?.length ? (
              <a className="text-primary hover:underline" href="/ether/services/plexservers">
                {t("Manage Plex Media Server Sync")}
              </a>
            ) : undefined
          }
        >
          {servers.error ? (
            <ErrorPanel error={servers.error} onRetry={() => void servers.reload()} />
          ) : null}
          <Select
            id="plex-import-server"
            value={serverID}
            disabled={importing || servers.loading || !!servers.error}
            onChange={(e) => edit(setServerID)(e.currentTarget.value)}
          >
            <option value="">{t("Select a server…")}</option>
            {(servers.data ?? []).map((server) => (
              <option key={server.id} value={server.id}>
                {server.name}
              </option>
            ))}
          </Select>
        </SettingsRow>
        <SettingsRow
          setting="viewer-import-plex-token"
          stacked
          title={<label htmlFor="plex-import-token">{t("Source viewer’s Plex token")}</label>}
          description={t(
            "That viewer's access token on the source server. It's used for the preview and not stored.",
          )}
        >
          <PasswordInput
            id="plex-import-token"
            autoComplete="off"
            disabled={importing}
            value={token}
            onChange={(e) => edit(setToken)(e.currentTarget.value)}
          />
        </SettingsRow>
        {scanned !== null && (
          <Alert variant="info" role="status">
            <AlertDescription>
              {t("Reading the Plex server… {count} scanned", { count: scanned })}
            </AlertDescription>
          </Alert>
        )}
        {previewError && (
          <Alert variant="destructive" role="alert">
            <AlertDescription>{previewError}</AlertDescription>
          </Alert>
        )}
      </SettingsSection>
      {review}
    </>
  );
}

const CSV_SERVICES = [
  { value: "letterboxd", label: "Letterboxd" },
  { value: "trakt", label: "Trakt" },
];
const CSV_KINDS = localized(() => [
  { value: "history", label: t("History") },
  { value: "ratings", label: t("Ratings") },
  { value: "watchlist", label: t("Watchlist") },
]);

function CsvTools({ viewer }: { viewer: number }) {
  const [format, setFormat] = useState("letterboxd");
  const [kind, setKind] = useState("history");
  const { setPlan, busy, run, review, importing } = useImportPlan(
    "csv-import-review",
    viewer,
    "csv",
  );
  const query = `viewer=${viewer}&format=${format}&kind=${kind}`;
  const edit = (fn: (v: string) => void) => (v: string) => {
    fn(v);
    setPlan(null);
  };
  return (
    <>
      <SettingsSection
        title={t("Trakt and Letterboxd files")}

        footer={
          <div className="flex flex-wrap items-center justify-end gap-2">
            <Button
              size="sm"
              variant="outline"
              disabled={busy || !viewer}
              onClick={() =>
                void run(() =>
                  download(`/migration/csv/export?${query}`, `ether-${format}-${kind}.csv`),
                )
              }
            >
              <Download size={14} /> {t("Export CSV")}
            </Button>
            <FilePick
              label={t("Preview a CSV import")}
              accept=".csv,text/csv"
              disabled={busy || importing || !viewer}
              onFile={(file) =>
                void run(async () => {
                  setPlan(
                    (await upload(`/migration/csv/preview?${query}`, file, "text/csv")) as Plan,
                  );
                })
              }
            />
          </div>
        }
      >
        <SettingsRow
          setting="viewer-import-csv-service"
          title={t("Service")}
          control={
            <div className="w-full sm:w-48">
              <SearchSelect
                {...searchSelectLabels()}
                ariaLabel={t("CSV service")}
                disabled={importing}
                value={format}
                onChange={edit(setFormat)}
                options={CSV_SERVICES}
              />
            </div>
          }
        />
        <SettingsRow
          setting="viewer-import-csv-contents"
          title={t("Contents")}
          control={
            <div className="w-full sm:w-48">
              <SearchSelect
                {...searchSelectLabels()}
                ariaLabel={t("CSV contents")}
                disabled={importing}
                value={kind}
                onChange={edit(setKind)}
                options={CSV_KINDS}
              />
            </div>
          }
        />
      </SettingsSection>
      {review}
    </>
  );
}
