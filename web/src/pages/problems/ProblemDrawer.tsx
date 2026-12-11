import { Badge, Button, buttonVariants, confirmDialog, toast } from "@braedonsaunders/appkit-ui";
import {
  BellOff,
  CheckCircle2,
  Download,
  ExternalLink,
  RotateCcw,
  Sparkles,
  Wrench,
} from "lucide-react";
import { useState, type ReactNode } from "react";
import { Link } from "react-router-dom";
import { useApp } from "../../app-context";
import { CopyButton } from "../../components/CopyButton";
import { Drawer } from "../../components/Drawer";
import { askEther } from "../../components/agent/ask";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { StatusDot } from "../../components/status";
import { t, tn } from "../../i18n";
import { errorMessage } from "../../lib/api";
import { formatDateTime, relativeTime } from "../../lib/format";
import { useAsync } from "../../lib/hooks";
import {
  STATUS_LABEL,
  problemHeadline,
  problemLine,
  problemText,
  problemsApi,
  refreshProblemSummary,
  severityLevel,
  useProblemsChanged,
  type Problem,
  type ProblemFix,
  type ProblemStatus,
  type ProblemSummary,
} from "../../lib/problems";
import { ProblemTimeline } from "./ProblemTimeline";

export function statusVariant(status: ProblemStatus): "warning" | "success" | "secondary" {
  return status === "open" ? "warning" : status === "resolved" ? "success" : "secondary";
}

function Block({ title, children }: { title: string; children: ReactNode }) {
  return (
    <section aria-label={title} className="space-y-2">
      <h3 className="text-xs font-semibold uppercase tracking-wider text-fg-subtle">{title}</h3>
      {children}
    </section>
  );
}

function saveBlob(blob: Blob, name: string) {
  const url = URL.createObjectURL(blob);
  const anchor = document.createElement("a");
  anchor.href = url;
  anchor.download = name;
  anchor.click();
  window.setTimeout(() => URL.revokeObjectURL(url), 1000);
}

/** One problem in full: what happened, who it hit, what Ether did, how to fix it, and the evidence. */
export function ProblemDrawer({
  id,
  onClose,
  onChanged,
  onOpenProblem,
  canChange,
}: {
  id: string | null;
  onClose: () => void;
  /** Runs after Resolve, Reopen, Mute or a fix changed the problem. */
  onChanged: () => void;
  /** Opens a related problem in this drawer. */
  onOpenProblem: (id: string) => void;
  /** The owner (not a read-only admin) may resolve and mute. */
  canChange: boolean;
}) {
  // Ask Ether is the owner's agent; admins don't have it.
  const owner = !useApp().boot.admins;
  const problem = useAsync(
    (signal) => (id ? problemsApi.get(id, signal) : Promise.resolve(null)),
    [id],
  );
  useProblemsChanged(() => {
    if (id) void problem.reload();
  });
  const p = problem.data && problem.data.id === id ? problem.data : null;
  const [busy, setBusy] = useState("");

  const run = async (key: string, task: () => Promise<unknown>, done: string) => {
    setBusy(key);
    try {
      await task();
      toast.success(done);
      await Promise.all([problem.reload(), refreshProblemSummary()]);
      onChanged();
    } catch (e) {
      toast.error(t("That didn't work"), { description: errorMessage(e) });
    } finally {
      setBusy("");
    }
  };

  const mute = async (target: Problem) => {
    if (
      !(await confirmDialog({
        title: t("Mute this kind of problem?"),
        message: t(
          "Ether stops listing new problems like this for {name}. You can reopen it at any time.",
          { name: target.subject.name },
        ),
        confirmLabel: t("Mute"),
      }))
    )
      return;
    await run("mute", () => problemsApi.mute(target.id), t("Muted"));
  };

  const ask = async (target: Problem) => {
    setBusy("ask");
    try {
      const r = await problemsApi.ask(target.id);
      askEther(r.prompt);
    } catch (e) {
      toast.error(t("Couldn't open Ask Ether"), { description: errorMessage(e) });
    } finally {
      setBusy("");
    }
  };

  const download = async (target: Problem) => {
    setBusy("bundle");
    try {
      const blob = await problemsApi.bundle(target.id);
      const ext = /zip/.test(blob.type) ? "zip" : "txt";
      saveBlob(blob, `ether-problem-${target.id}.${ext}`);
    } catch (e) {
      toast.error(t("Couldn't download the support file"), { description: errorMessage(e) });
    } finally {
      setBusy("");
    }
  };

  const fixButton = (fix: ProblemFix, primary: boolean) =>
    fix.kind === "action" ? (
      canChange ? (
        <Button
          key={`${fix.kind}:${fix.href}`}
          size="sm"
          variant={primary ? "default" : "outline"}
          disabled={Boolean(busy)}
          onClick={() => void run(`fix:${fix.href}`, () => problemsApi.runFix(fix), t("Done"))}
        >
          <Wrench size={14} /> {problemLine(fix)}
        </Button>
      ) : null
    ) : /^https?:\/\//.test(fix.href) ? (
      <a
        key={`${fix.kind}:${fix.href}`}
        href={fix.href}
        target="_blank"
        rel="noreferrer"
        className={buttonVariants({ size: "sm", variant: primary ? "default" : "outline" })}
      >
        <ExternalLink size={14} /> {problemLine(fix)}
      </a>
    ) : (
      <Link
        key={`${fix.kind}:${fix.href}`}
        to={fix.href}
        className={buttonVariants({ size: "sm", variant: primary ? "default" : "outline" })}
      >
        {problemLine(fix)}
      </Link>
    );

  const headline = p ? problemHeadline(p) : null;
  const title = headline ?? t("Problem");
  return (
    <Drawer
      open={id != null}
      onClose={onClose}
      size="lg"
      title={title}
      documentTitle={headline}
      footer={
        p ? (
          <div className="flex w-full flex-wrap items-center gap-2">
            <Button
              variant="outline"
              size="sm"
              disabled={busy === "bundle"}
              onClick={() => void download(p)}
            >
              <Download size={14} /> {t("Download for support")}
            </Button>
            {canChange ? (
              <div className="ml-auto flex flex-wrap items-center gap-2">
                {p.status !== "muted" && p.type !== "recorded" ? (
                  <Button
                    variant="ghost"
                    size="sm"
                    disabled={Boolean(busy)}
                    onClick={() => void mute(p)}
                  >
                    <BellOff size={14} /> {t("Mute this kind")}
                  </Button>
                ) : null}
                {p.status === "open" ? (
                  <Button
                    size="sm"
                    disabled={Boolean(busy)}
                    onClick={() =>
                      void run("resolve", () => problemsApi.resolve(p.id), t("Marked as resolved"))
                    }
                  >
                    <CheckCircle2 size={14} /> {t("Resolve")}
                  </Button>
                ) : (
                  <Button
                    variant="outline"
                    size="sm"
                    disabled={Boolean(busy)}
                    onClick={() =>
                      void run("reopen", () => problemsApi.reopen(p.id), t("Reopened"))
                    }
                  >
                    <RotateCcw size={14} /> {t("Reopen")}
                  </Button>
                )}
              </div>
            ) : null}
          </div>
        ) : undefined
      }
    >
      {problem.error && !p ? (
        <ErrorPanel error={problem.error} onRetry={() => void problem.reload()} />
      ) : !p ? (
        <LoadingRows rows={5} />
      ) : (
        <div className="space-y-6">
          <div className="flex flex-wrap items-center gap-x-3 gap-y-1.5 text-sm text-fg-muted">
            {p.ref ? <span className="font-mono text-xs text-fg-subtle">{p.ref}</span> : null}
            <Badge variant={statusVariant(p.status)}>
              <StatusDot level={severityLevel(p.severity)} className="size-2" />
              {STATUS_LABEL[p.status] ?? p.status}
            </Badge>
            <span title={formatDateTime(p.firstSeen)}>
              {t("First happened {when}", { when: relativeTime(p.firstSeen) })}
            </span>
            <span title={formatDateTime(p.lastSeen)}>
              {t("Last happened {when}", { when: relativeTime(p.lastSeen) })}
            </span>
            <span>{tn(p.occurrences, "{count} time", "{count} times")}</span>
            {p.cameBack ? (
              <span>{tn(p.cameBack, "Came back {count} time", "Came back {count} times")}</span>
            ) : null}
            {p.resolvedAt ? (
              <span title={formatDateTime(p.resolvedAt)}>
                {t("Resolved {when}", { when: relativeTime(p.resolvedAt) })}
              </span>
            ) : null}
          </div>

          <Block title={t("What happened")}>
            <p className="text-pretty text-sm text-fg">
              {problemText(p.summaryKey, p.summaryParams, p.summary)}
            </p>
            {owner ? (
              <Button
                variant="outline"
                size="sm"
                disabled={busy === "ask"}
                onClick={() => void ask(p)}
              >
                <Sparkles size={14} /> {t("Ask Ether")}
              </Button>
            ) : null}
          </Block>

          {p.error ? (
            <Block title={t("The error")}>
              <pre
                aria-label={t("The error")}
                className="max-h-48 overflow-auto whitespace-pre-wrap break-words rounded-lg border border-border bg-bg-subtle px-3.5 py-3 font-mono text-xs text-fg"
              >
                {p.error}
              </pre>
              <CopyButton value={p.error} label={t("Copy the error")} />
            </Block>
          ) : null}

          <Affected problem={p} />

          {p.alreadyDone.length ? (
            <Block title={t("What Ether already did")}>
              <ul className="space-y-1.5 text-sm text-fg">
                {p.alreadyDone.map((line, i) => (
                  <li key={i} className="flex items-start gap-2">
                    <CheckCircle2 size={14} className="mt-0.5 shrink-0 text-success" aria-hidden />
                    <span className="text-pretty">{problemLine(line)}</span>
                  </li>
                ))}
              </ul>
            </Block>
          ) : null}

          {p.fixes.length ? (
            <Block title={t("How to fix it")}>
              <div className="flex flex-wrap gap-2">
                {p.fixes.map((fix, i) => fixButton(fix, i === 0))}
              </div>
            </Block>
          ) : null}

          <Related problems={p.related} onOpen={onOpenProblem} />

          <Block title={t("Timeline")}>
            <ProblemTimeline entries={p.timeline} />
          </Block>
        </div>
      )}
    </Drawer>
  );
}

function Affected({ problem }: { problem: Problem }) {
  const { viewers, devices, titles } = problem.affectedDetail;
  const plays = problem.affected.plays;
  if (!viewers.length && !devices.length && !titles.length && !plays) return null;
  const row = (label: string, names: string[]) =>
    names.length ? (
      <div className="grid grid-cols-[7rem_1fr] gap-3 py-1.5 text-sm">
        <dt className="text-fg-muted">{label}</dt>
        <dd className="min-w-0 break-words text-fg">{names.join(", ")}</dd>
      </div>
    ) : null;
  return (
    <Block title={t("Who was affected")}>
      <dl className="divide-y divide-border-subtle rounded-lg border border-border px-3.5">
        {row(
          t("Viewers"),
          viewers.map((v) => v.name),
        )}
        {row(
          t("Devices"),
          devices.map((d) => d.name),
        )}
        {row(
          t("Titles"),
          titles.map((x) => x.title),
        )}
        {plays ? (
          <div className="grid grid-cols-[7rem_1fr] gap-3 py-1.5 text-sm">
            <dt className="text-fg-muted">{t("Plays")}</dt>
            <dd className="text-fg">{tn(plays, "{count} Play", "{count} Plays")}</dd>
          </div>
        ) : null}
      </dl>
    </Block>
  );
}

/** Other problems that touched the same titles or releases. */
function Related({
  problems,
  onOpen,
}: {
  problems: ProblemSummary[];
  onOpen: (id: string) => void;
}) {
  if (!problems.length) return null;
  return (
    <Block title={t("Related problems")}>
      <ul className="divide-y divide-border-subtle rounded-lg border border-border">
        {problems.map((r) => (
          <li key={r.id}>
            <button
              type="button"
              onClick={() => onOpen(r.id)}
              className="flex w-full items-center gap-3 px-3.5 py-2 text-left text-sm transition-colors hover:bg-bg-subtle focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
            >
              <StatusDot level={severityLevel(r.severity)} />
              {r.ref ? (
                <span className="shrink-0 font-mono text-xs text-fg-subtle">{r.ref}</span>
              ) : null}
              <span className="min-w-0 flex-1 truncate text-fg">{problemHeadline(r)}</span>
              <Badge variant={statusVariant(r.status)}>{STATUS_LABEL[r.status] ?? r.status}</Badge>
            </button>
          </li>
        ))}
      </ul>
    </Block>
  );
}
