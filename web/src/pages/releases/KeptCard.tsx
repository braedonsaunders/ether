import { Badge, Button, confirmDialog } from "@braedonsaunders/appkit-ui";
import { ChevronDown, ChevronUp, RotateCcw, Search, X } from "lucide-react";
import { useId, useState, type ReactNode } from "react";
import { Link } from "react-router-dom";
import { CopyButton } from "../../components/CopyButton";
import { LoadingRows } from "../../components/feedback";
import { t } from "../../i18n";
import { errorMessage } from "../../lib/api";
import { formatBytes, formatDateTime, relativeTime } from "../../lib/format";
import {
  KEPT_KIND_LABEL,
  canRetry,
  canSearch,
  canUnkeep,
  keptAccountName,
  keptApi,
  keptHint,
  keptHowChosen,
  keptKind,
  keptKindVariant,
  keptLine,
  keptName,
  keptOrigin,
  keptRefusal,
  keptSelectionStop,
  type KeptKeep,
  type KeptTitle,
} from "../../lib/kept";
import { releaseTitleHref } from "../libraries/browser/releaseTitleHref";
import { ReleaseName } from "./ReleaseName";

/** A stored time in full, with how long ago or ahead it is. */
function When({ at }: { at: string }) {
  return (
    <>
      {formatDateTime(at)} · {relativeTime(at)}
    </>
  );
}

/**
 * One kept film or episode: its state in one plain line, what a manager can
 * do, and (opened, managers only) what Keep stored about it.
 */
export function KeptCard({
  keep,
  manage,
  open,
  loaded,
  onToggle,
  canOpen,
  onChanged,
  onRetryDetails,
  onRemoved,
}: {
  keep: KeptKeep;
  manage: boolean;
  open: boolean;
  /** The details read has answered, or failed. */
  loaded: boolean | "failed";
  onToggle: () => void;
  /** Whether the caller may open a console address (the title link). */
  canOpen: (href: string) => boolean;
  /** Read the title again after an action; settles when the read has. */
  onChanged: (key: string) => Promise<boolean>;
  /** Read the details again after a failed read. */
  onRetryDetails: (key: string) => Promise<void>;
  /** The caller's keep is gone; the page drops or rereads the card. */
  onRemoved: (key: string, stillKept: boolean) => Promise<unknown>;
}) {
  const row: KeptTitle | undefined = keep.titles[0];
  const name = keptName(keep);
  const detailsId = useId();
  const [busy, setBusy] = useState(false);
  const [note, setNote] = useState<string | null>(null);
  if (!row) return null;
  const kind = keptKind(row.state);
  const hint = manage ? keptHint(row.state) : null;
  const href = releaseTitleHref(keep.key);

  const run = async (fn: () => Promise<void>) => {
    setBusy(true);
    setNote(null);
    try {
      await fn();
    } catch (e) {
      setNote(keptRefusal(e) ?? errorMessage(e));
    } finally {
      setBusy(false);
    }
  };
  const act = (action: "retry" | "search") =>
    run(async () => {
      await keptApi.act(keep.key, action);
      if (!(await onChanged(keep.key))) setNote(t("Could not refresh this title. Try again."));
    });
  const unkeep = async () => {
    const ok = await confirmDialog({
      title: t("Stop keeping {title}?", { title: name }),
      message: t("Nothing is deleted from your accounts."),
      confirmLabel: t("Stop keeping"),
    });
    if (!ok) return;
    await run(async () => {
      const out = await keptApi.unkeep(keep.key);
      // The note says what changed; the card already shows it, whatever the
      // reread answers.
      if (out.stillKept) setNote(t("Someone else still keeps this title."));
      await onRemoved(keep.key, out.stillKept);
    });
  };

  return (
    <article className="rounded-lg border border-border bg-surface p-3.5 text-sm" aria-label={name}>
      <header className="flex min-w-0 flex-wrap items-start justify-between gap-2">
        <div className="min-w-0 flex-1">
          {canOpen(href) ? (
            <Link to={href} className="break-words font-medium text-fg hover:underline">
              {name}
            </Link>
          ) : (
            <p className="break-words font-medium text-fg">{name}</p>
          )}
          {!keep.mine ? (
            <p className="text-xs text-fg-muted">{t("Kept by someone else")}</p>
          ) : keep.keptByOthers ? (
            <p className="text-xs text-fg-muted">{t("Someone else keeps it too")}</p>
          ) : null}
        </div>
        <div className="flex shrink-0 flex-col items-end gap-1">
          <Badge variant={keptKindVariant(kind)}>{KEPT_KIND_LABEL[kind]}</Badge>
          {manage ? (
            <Button
              variant="ghost"
              size="sm"
              aria-expanded={open}
              aria-controls={detailsId}
              onClick={onToggle}
            >
              {open ? <ChevronUp size={14} aria-hidden /> : <ChevronDown size={14} aria-hidden />}
              {t("Details")}
            </Button>
          ) : null}
        </div>
      </header>
      <div className="mt-1.5 space-y-1">
        <p className="break-words text-fg">{keptLine(row)}</p>
        {hint ? <p className="text-fg">{hint}</p> : null}
        {row.nextAt ? (
          <p className="text-xs text-fg-muted">
            {t("Next try {when}", {
              when: `${formatDateTime(row.nextAt)} · ${relativeTime(row.nextAt)}`,
            })}
          </p>
        ) : null}
        {row.working ? (
          <p className="text-xs text-fg-muted" role="status">
            {t("Working on it now")}
          </p>
        ) : null}
        {row.release ? (
          <div className="min-w-0 text-sm">
            <p className="text-xs text-fg-muted">
              {t("Release")}
              {row.release.size > 0 ? ` · ${formatBytes(row.release.size)}` : ""}
            </p>
            <ReleaseName name={row.release.name} />
          </div>
        ) : null}
        {note ? (
          <p className="text-fg" role="status">
            {note}
          </p>
        ) : null}
      </div>
      {manage && (canSearch(row) || canRetry(row) || canUnkeep(keep)) ? (
        <div className="mt-3 flex flex-wrap gap-2 border-t border-border/60 pt-3">
          {canSearch(row) ? (
            <Button variant="outline" disabled={busy} onClick={() => void act("search")}>
              <Search size={14} aria-hidden /> {t("Search")}
            </Button>
          ) : null}
          {canRetry(row) ? (
            <Button variant="outline" disabled={busy} onClick={() => void act("retry")}>
              <RotateCcw size={14} aria-hidden /> {t("Retry")}
            </Button>
          ) : null}
          {canUnkeep(keep) ? (
            <Button variant="ghost" disabled={busy} onClick={() => void unkeep()}>
              <X size={14} aria-hidden /> {t("Stop keeping")}
            </Button>
          ) : null}
        </div>
      ) : null}
      {manage && open ? (
        <KeptDetails
          id={detailsId}
          keep={keep}
          row={row}
          loaded={loaded}
          onRetry={() => void onRetryDetails(keep.key)}
        />
      ) : null}
    </article>
  );
}

/** What Keep stored about a title; only what the API returned is shown. */
function KeptDetails({
  id,
  keep,
  row,
  loaded,
  onRetry,
}: {
  id: string;
  keep: KeptKeep;
  row: KeptTitle;
  loaded: boolean | "failed";
  onRetry: () => void;
}) {
  if (loaded === "failed")
    return (
      <div id={id} className="mt-2 flex flex-wrap items-center gap-2 text-sm text-fg" role="status">
        {t("Could not read the details.")}
        <Button variant="outline" onClick={onRetry}>
          {t("Try again")}
        </Button>
      </div>
    );
  if (!loaded)
    return (
      <div id={id} className="mt-2">
        <LoadingRows rows={2} />
      </div>
    );
  const item = (term: string, value: ReactNode) => (
    <div className="min-w-0">
      <dt className="text-xs text-fg-muted">{term}</dt>
      <dd className="min-w-0 break-words text-fg">{value}</dd>
    </div>
  );
  const how = keptHowChosen(row.boundBy);
  const job = row.job;
  return (
    <div id={id} className="mt-2 rounded-md border border-border/60 p-3">
      <dl className="space-y-2 text-sm">
        {row.copies?.length
          ? item(
              t("Where it is"),
              <ul className="space-y-1.5">
                {row.copies.map((c) => (
                  <li key={c.account}>
                    <p>{keptAccountName(c)}</p>
                    {keptOrigin(c.origin) ? (
                      <p className="text-xs text-fg-muted">{keptOrigin(c.origin)}</p>
                    ) : null}
                    {c.seenAt ? (
                      <p className="text-xs text-fg-muted">
                        {t("Last seen there: {when}", {
                          when: `${formatDateTime(c.seenAt)} · ${relativeTime(c.seenAt)}`,
                        })}
                      </p>
                    ) : null}
                  </li>
                ))}
              </ul>,
            )
          : null}
        {row.infoHash
          ? item(
              t("Info hash"),
              <div className="flex flex-wrap items-center gap-2">
                <code className="min-w-0 break-all font-mono text-xs text-fg">{row.infoHash}</code>
                <CopyButton value={row.infoHash} label={t("Copy info hash")} />
              </div>,
            )
          : null}
        {how || row.matchesPin
          ? item(
              t("How it was chosen"),
              <>
                {how ? <p>{how}</p> : null}
                {row.matchesPin ? <p>{t("Matches your pin")}</p> : null}
              </>,
            )
          : null}
        {row.boundAt ? item(t("Chosen"), <When at={row.boundAt} />) : null}
        {job?.selectionStop
          ? item(t("Why file selection stopped"), keptSelectionStop(job.selectionStop))
          : null}
        {job?.tried ? item(t("Releases tried"), job.tried) : null}
        {job?.adds ? item(t("Adds sent"), job.adds) : null}
        {job?.waitingSince ? item(t("Waiting since"), <When at={job.waitingSince} />) : null}
        {keep.createdAt ? item(t("Kept since"), <When at={keep.createdAt} />) : null}
      </dl>
    </div>
  );
}
