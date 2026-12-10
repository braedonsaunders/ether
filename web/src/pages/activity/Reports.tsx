import { Badge, Button, EmptyState, toast } from "@braedonsaunders/appkit-ui";
import { Ban, Flag, X } from "lucide-react";
import { useState } from "react";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { t, tn } from "../../i18n";
import { apiFetch, errorMessage } from "../../lib/api";
import { relativeTime } from "../../lib/format";
import type { AsyncState } from "../../lib/hooks";
import { badReleaseReasonLabel, useBadRelease } from "./BadRelease";

export interface ReleaseReport {
  id: number;
  userId: number;
  username: string;
  releaseId: string;
  releaseName: string;
  title: string;
  reason: string;
  note?: string;
  createdAt: string;
}

/** Every open report about one release. */
export interface ReleaseReportGroup {
  releaseId: string;
  releaseName: string;
  ratingKey?: number;
  title: string;
  count: number;
  latest: string;
  reports: ReleaseReport[];
}

export interface ReleaseReportsPage {
  groups: ReleaseReportGroup[];
  open: number;
}

export function fetchReleaseReports(signal?: AbortSignal): Promise<ReleaseReportsPage> {
  return apiFetch<ReleaseReportsPage>("/bad-releases/reports", { signal });
}

/** Activity › Reports: viewers' reports of bad versions, one row per release. */
export function Reports({
  state,
  onChanged,
}: {
  state: AsyncState<ReleaseReportsPage | undefined>;
  onChanged: () => void;
}) {
  const [busy, setBusy] = useState<string | null>(null);
  const bad = useBadRelease(() => {
    void state.reload();
    onChanged();
  });

  const dismiss = async (releaseId: string) => {
    setBusy(releaseId);
    try {
      await apiFetch("/bad-releases/reports/dismiss", {
        method: "POST",
        body: JSON.stringify({ releaseId }),
      });
      toast.success(t("Report dismissed"));
      await state.reload();
      onChanged();
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      setBusy(null);
    }
  };

  if (state.error && !state.data)
    return <ErrorPanel error={state.error} onRetry={() => void state.reload()} />;
  if (!state.data) return <LoadingRows rows={3} />;
  const groups = state.data.groups ?? [];
  return (
    <>
      <p className="text-sm text-fg-muted">
        {t(
          "Viewers report versions that play badly. Block one to switch its viewers to another version, or dismiss the report.",
        )}
      </p>
      {groups.length ? (
        <ul className="divide-y divide-border overflow-hidden rounded-xl border border-border bg-surface">
          {groups.map((g) => (
            <li key={g.releaseId} className="space-y-3 p-4">
              <div className="flex flex-wrap items-start justify-between gap-3">
                <div className="min-w-0 space-y-1">
                  <p className="flex flex-wrap items-center gap-2 font-medium text-fg">
                    {g.title || t("Unknown title")}
                    {g.count > 1 ? (
                      <Badge variant="warning">
                        {tn(g.count, "{count} report", "{count} reports")}
                      </Badge>
                    ) : null}
                  </p>
                  <p className="break-all font-mono text-xs text-fg-muted">
                    {g.releaseName || g.releaseId}
                  </p>
                </div>
                <div className="flex shrink-0 gap-2">
                  <Button
                    variant="outline"
                    size="sm"
                    disabled={busy === g.releaseId}
                    onClick={() => void dismiss(g.releaseId)}
                  >
                    <X size={13} /> {t("Dismiss")}
                  </Button>
                  <Button
                    variant="destructive"
                    size="sm"
                    disabled={busy === g.releaseId}
                    onClick={() =>
                      bad.open({
                        releaseId: g.releaseId,
                        releaseName: g.releaseName,
                        title: g.title,
                        ratingKey: g.ratingKey,
                      })
                    }
                  >
                    <Ban size={13} /> {t("Block and find another")}
                  </Button>
                </div>
              </div>
              <ul className="space-y-1.5">
                {g.reports.map((r) => (
                  <li key={r.id} className="text-sm text-fg">
                    <span className="font-medium">{r.username || t("Unknown viewer")}</span>
                    {" · "}
                    {badReleaseReasonLabel(r.reason)}
                    {" · "}
                    <span className="text-fg-muted">{relativeTime(r.createdAt)}</span>
                    {r.note ? (
                      <span className="block break-words text-xs text-fg-muted">“{r.note}”</span>
                    ) : null}
                  </li>
                ))}
              </ul>
            </li>
          ))}
        </ul>
      ) : (
        <EmptyState
          icon={<Flag />}
          title={t("No open reports")}
          description={t(
            "When a viewer reports a bad version on their account page, it shows up here.",
          )}
        />
      )}
      {bad.dialog}
    </>
  );
}
