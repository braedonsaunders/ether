import {
  Alert,
  AlertDescription,
  Badge,
  Button,
  buttonVariants,
  toast,
} from "@braedonsaunders/appkit-ui";
import { Ban, BellOff, CheckCircle2, Download, History, RotateCcw, Sparkles } from "lucide-react";
import { useState, type ReactNode } from "react";
import { Link } from "react-router-dom";
import { useAppOptional } from "../../app-context";
import { askEther } from "../../components/agent/ask";
import { fetchAgentStatus } from "../../components/agent/agentApi";
import { CopyButton } from "../../components/CopyButton";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { StatusDot } from "../../components/status";
import { t, tn } from "../../i18n";
import { errorMessage } from "../../lib/api";
import { formatDateTime, relativeTime } from "../../lib/format";
import { useAsync } from "../../lib/hooks";
import {
  categoryLabel,
  downloadProblemBundle,
  fetchProblem,
  fixLabel,
  problemPlainLine,
  problemPrompt,
  setProblemStatus,
  severityLabel,
  severityLevel,
  statusLabel,
  type ProblemDetail,
  type ProblemStatus,
  type ProblemTimelineItem,
} from "../../lib/problems";
import { useBadRelease } from "../activity/BadRelease";

/** One situation in full: what happened, to whom, what to do about it. */
export function ProblemDrawer({
  problemRef,
  onClose,
  onOpen,
  onChanged,
}: {
  problemRef: string | null;
  onClose: () => void;
  onOpen: (ref: string) => void;
  onChanged: () => void;
}) {
  const detail = useAsync(
    async (signal) => (problemRef ? fetchProblem(problemRef, signal) : undefined),
    [problemRef],
  );
  const d = detail.data?.situation.ref === problemRef ? detail.data : undefined;
  return (
    <Drawer
      open={Boolean(problemRef)}
      onClose={onClose}
      size="lg"
      title={d?.situation.title ?? problemRef ?? t("Problem")}
      documentTitle={d?.situation.title ?? problemRef}
    >
      {detail.error && !d ? (
        <ErrorPanel error={detail.error} onRetry={() => void detail.reload()} />
      ) : !d ? (
        <LoadingRows rows={6} />
      ) : (
        <ProblemBody
          d={d}
          onOpen={onOpen}
          onChanged={() => {
            void detail.reload();
            onChanged();
          }}
        />
      )}
    </Drawer>
  );
}

function Section({ title, children }: { title: string; children: ReactNode }) {
  return (
    <section aria-label={title} className="space-y-2">
      <h3 className="text-xs font-semibold uppercase tracking-wider text-fg-subtle">{title}</h3>
      {children}
    </section>
  );
}

export function ProblemBody({
  d,
  onOpen,
  onChanged,
}: {
  d: ProblemDetail;
  onOpen: (ref: string) => void;
  onChanged: () => void;
}) {
  const app = useAppOptional();
  const s = d.situation;
  const [busy, setBusy] = useState("");
  const [needsModel, setNeedsModel] = useState(false);
  const bad = useBadRelease(() => onChanged());
  const plain = problemPlainLine(s);
  const playId = d.timeline.find((i) => i.playId)?.playId;
  const release = d.occurrences.find((o) => o.releaseId);
  const releaseId = s.category === "reports" ? s.subject : release?.releaseId;

  const change = async (status: ProblemStatus) => {
    setBusy(status);
    try {
      await setProblemStatus(s.ref, status);
      toast.success(
        status === "resolved"
          ? t("Problem resolved")
          : status === "muted"
            ? t("Problem muted")
            : t("Problem reopened"),
      );
      onChanged();
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      setBusy("");
    }
  };

  const ask = async () => {
    setBusy("ask");
    try {
      const status = await fetchAgentStatus();
      if (!status.enabled) {
        setNeedsModel(true);
        return;
      }
      askEther(await problemPrompt(s.ref));
    } catch (e) {
      toast.error(t("Couldn't ask Ether"), { description: errorMessage(e) });
    } finally {
      setBusy("");
    }
  };

  const download = async () => {
    setBusy("bundle");
    try {
      await downloadProblemBundle(s.ref);
    } catch (e) {
      toast.error(t("Couldn't download the problem"), { description: errorMessage(e) });
    } finally {
      setBusy("");
    }
  };

  const affected: [string, string[] | undefined][] = [
    [t("Viewers"), s.affected?.viewers],
    [t("Titles"), s.affected?.titles],
    [t("Devices"), s.affected?.devices],
    [t("Sources"), s.affected?.sources],
    [t("Servers"), s.affected?.nodes],
  ];

  return (
    <div className="space-y-6">
      <div className="space-y-2">
        <div className="flex flex-wrap items-center gap-2">
          <StatusDot level={severityLevel(s.severity)} />
          <Badge
            variant={
              s.severity === "critical" || s.severity === "error"
                ? "destructive"
                : s.severity === "warning"
                  ? "warning"
                  : "secondary"
            }
          >
            {severityLabel(s.severity)}
          </Badge>
          <Badge variant="secondary">{categoryLabel(s.category)}</Badge>
          <Badge variant={s.status === "resolved" ? "success" : "secondary"}>
            {statusLabel(s.status)}
          </Badge>
          <span className="font-mono text-xs text-fg-subtle">{t("Ref {ref}", { ref: s.ref })}</span>
        </div>
        {plain ? <p className="text-sm text-fg [overflow-wrap:anywhere]">{plain}</p> : null}
        {s.summary && s.summary !== plain ? (
          <p className="text-sm text-fg-muted [overflow-wrap:anywhere]">{s.summary}</p>
        ) : null}
      </div>

      <div className="flex flex-wrap gap-2">
        {s.status === "open" ? (
          <>
            <Button size="sm" disabled={!!busy} onClick={() => void change("resolved")}>
              <CheckCircle2 size={14} /> {t("Resolve")}
            </Button>
            <Button
              size="sm"
              variant="outline"
              disabled={!!busy}
              onClick={() => void change("muted")}
            >
              <BellOff size={14} /> {t("Mute")}
            </Button>
          </>
        ) : (
          <>
            <Button
              size="sm"
              variant="outline"
              disabled={!!busy}
              onClick={() => void change("open")}
            >
              <RotateCcw size={14} /> {t("Reopen")}
            </Button>
            {s.status === "muted" ? (
              <Button size="sm" disabled={!!busy} onClick={() => void change("resolved")}>
                <CheckCircle2 size={14} /> {t("Resolve")}
              </Button>
            ) : null}
          </>
        )}
        {app?.boot.admins ? null : (
          <Button size="sm" variant="outline" disabled={!!busy} onClick={() => void ask()}>
            <Sparkles size={14} /> {t("Ask Ether")}
          </Button>
        )}
        <Button size="sm" variant="outline" disabled={!!busy} onClick={() => void download()}>
          <Download size={14} /> {t("Download redacted report")}
        </Button>
        {playId ? (
          <Link
            to={`/activity/history?play=${encodeURIComponent(playId)}`}
            className={buttonVariants({ size: "sm", variant: "outline" })}
          >
            <History size={14} /> {t("Open in History")}
          </Link>
        ) : null}
      </div>
      {needsModel ? (
        <Alert>
          <AlertDescription>
            {t("Ask Ether needs a language model before it can look at this problem.")}{" "}
            <Link to="/services/llm" className="font-medium text-primary hover:underline">
              {t("Open Language model settings")}
            </Link>
          </AlertDescription>
        </Alert>
      ) : null}
      {s.status === "muted" ? (
        <p className="text-sm text-fg-muted">
          {t("Muted: Ether keeps counting this problem but won't notify you about it.")}
        </p>
      ) : null}

      <Section title={t("Impact")}>
        <p className="text-sm text-fg">
          {tn(s.count, "Happened {count} time", "Happened {count} times")}
          {" · "}
          {t("first {first}, last {last}", {
            first: relativeTime(s.firstSeen),
            last: relativeTime(s.lastSeen),
          })}
          {s.recurrences
            ? ` · ${tn(s.recurrences, "came back {count} time", "came back {count} times")}`
            : ""}
        </p>
        <dl className="grid gap-x-4 gap-y-1 text-sm sm:grid-cols-[auto_1fr]">
          {affected
            .filter(([, list]) => list?.length)
            .map(([label, list]) => (
              <div key={label} className="contents">
                <dt className="text-fg-muted">{label}</dt>
                <dd className="text-fg [overflow-wrap:anywhere]">{list!.join(", ")}</dd>
              </div>
            ))}
        </dl>
      </Section>

      {d.fixes.length ? (
        <Section title={t("What to do")}>
          <ul className="space-y-1.5">
            {d.fixes.map((f) => (
              <li key={f.id} className="text-sm">
                {f.id === "block-release" && releaseId ? (
                  <Button
                    size="sm"
                    variant="destructive"
                    onClick={() =>
                      bad.open({
                        releaseId,
                        releaseName: release?.details.release,
                        title: release?.title ?? s.affected?.titles?.[0],
                        ratingKey: release?.ratingKey,
                      })
                    }
                  >
                    <Ban size={13} /> {fixLabel(f.id)}
                  </Button>
                ) : f.id === "dismiss-report" && s.status !== "resolved" ? (
                  <Button
                    size="sm"
                    variant="outline"
                    disabled={!!busy}
                    onClick={() => void change("resolved")}
                  >
                    {fixLabel(f.id)}
                  </Button>
                ) : f.href ? (
                  <Link to={f.href} className="font-medium text-primary hover:underline">
                    {fixLabel(f.id)}
                  </Link>
                ) : (
                  <span className="text-fg">{fixLabel(f.id)}</span>
                )}
              </li>
            ))}
          </ul>
        </Section>
      ) : null}

      {d.errors.length ? (
        <Section title={t("Error")}>
          <div className="space-y-2">
            <pre className="max-h-64 overflow-auto whitespace-pre-wrap break-all rounded-lg border border-border bg-bg-subtle p-3 font-mono text-xs text-fg">
              {d.errors.join("\n\n")}
            </pre>
            <CopyButton value={d.errors.join("\n\n")} label={t("Copy the error")} />
          </div>
        </Section>
      ) : null}

      <Section title={t("Timeline")}>
        <ol className="space-y-2 border-l border-border pl-4">
          {d.timeline.map((item, i) => (
            <TimelineRow key={i} item={item} />
          ))}
        </ol>
      </Section>

      {d.related.length ? (
        <Section title={t("Related problems")}>
          <ul className="space-y-1">
            {d.related.map((r) => (
              <li key={r.ref}>
                <button
                  type="button"
                  onClick={() => onOpen(r.ref)}
                  className="flex items-center gap-2 text-left text-sm text-primary hover:underline"
                >
                  <StatusDot level={severityLevel(r.severity)} />
                  {r.title}
                </button>
              </li>
            ))}
          </ul>
        </Section>
      ) : null}
      {bad.dialog}
    </div>
  );
}

function timelineLabel(item: ProblemTimelineItem): string {
  switch (item.type) {
    case "status":
      switch (item.kind) {
        case "resolved":
          return t("Resolved");
        case "muted":
          return t("Muted");
        case "unmuted":
          return t("Unmuted");
        default:
          return t("Came back");
      }
    case "play":
      return t("Play");
    case "log":
      return t("Server log");
    default:
      return t("Happened");
  }
}

function TimelineRow({ item }: { item: ProblemTimelineItem }) {
  return (
    <li className="relative text-sm">
      <span
        aria-hidden
        className="absolute -left-[1.3rem] top-1.5 size-2 rounded-full bg-border-strong"
      />
      <p className="flex flex-wrap items-baseline gap-x-2 text-xs text-fg-subtle">
        <time dateTime={item.at} title={formatDateTime(item.at)}>
          {relativeTime(item.at)}
        </time>
        <span className="font-medium text-fg-muted">{timelineLabel(item)}</span>
        {item.repeats && item.repeats > 1 ? <span>×{item.repeats}</span> : null}
      </p>
      <p className="text-fg [overflow-wrap:anywhere]">
        {item.message}
        {item.viewer || item.title ? (
          <span className="text-fg-muted">
            {" · "}
            {[item.viewer, item.title].filter(Boolean).join(" · ")}
          </span>
        ) : null}
      </p>
      {item.detail ? (
        <p className="font-mono text-xs text-fg-muted [overflow-wrap:anywhere]">{item.detail}</p>
      ) : null}
      {item.playId ? (
        <Link
          to={`/activity/history?play=${encodeURIComponent(item.playId)}`}
          className="text-xs font-medium text-primary hover:underline"
        >
          {t("Open this play")}
        </Link>
      ) : null}
    </li>
  );
}
