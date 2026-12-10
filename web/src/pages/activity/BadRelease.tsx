import { Button, Dialog, Textarea, toast } from "@braedonsaunders/appkit-ui";
import { Ban } from "lucide-react";
import { useId, useState, type ReactNode } from "react";
import { t, tn } from "../../i18n";
import { apiFetch, errorMessage } from "../../lib/api";

/** Why a release is bad. The server keeps the same list. */
export type BadReleaseReason = "fake" | "wrong_audio" | "out_of_sync" | "broken" | "other";

export const BAD_RELEASE_REASONS: BadReleaseReason[] = [
  "fake",
  "wrong_audio",
  "out_of_sync",
  "broken",
  "other",
];

export function badReleaseReasonLabel(reason: string): string {
  switch (reason) {
    case "fake":
      return t("Fake");
    case "wrong_audio":
      return t("Wrong audio or language");
    case "out_of_sync":
      return t("Out of sync");
    case "broken":
      return t("Broken or stutters");
    case "other":
      return t("Other");
    default:
      return reason;
  }
}

/** Longest note a viewer or the owner can add. */
export const MAX_RELEASE_NOTE = 280;

/** The release the owner is blocking. */
export interface BadReleaseTarget {
  releaseId: string;
  releaseName?: string;
  title?: string;
  ratingKey?: number;
}

export interface BadReleaseResult {
  releaseId: string;
  switched: number;
  keptCannotSwitch: number;
  keptNoAlternate: number;
  switching: number;
  reportsClosed: number;
}

/** POST /api/bad-releases/block with the release and the owner's reason. */
export function blockBadRelease(
  target: BadReleaseTarget,
  reason: BadReleaseReason | "",
  note: string,
): Promise<BadReleaseResult> {
  return apiFetch<BadReleaseResult>("/bad-releases/block", {
    method: "POST",
    body: JSON.stringify({
      releaseId: target.releaseId,
      reason,
      note: note.trim(),
      ...(target.releaseName ? { releaseName: target.releaseName } : {}),
      ...(target.title ? { title: target.title } : {}),
      ...(target.ratingKey && target.ratingKey > 0 ? { ratingKey: target.ratingKey } : {}),
    }),
  });
}

/** What happened to the streams, in plain words. */
export function badReleaseSummary(r: BadReleaseResult): string {
  const parts: string[] = [];
  if (r.switched)
    parts.push(
      tn(
        r.switched,
        "{count} stream switched to another version.",
        "{count} streams switched to another version.",
      ),
    );
  if (r.keptCannotSwitch)
    parts.push(
      tn(
        r.keptCannotSwitch,
        "{count} stream keeps playing because its app can't switch mid-play; it gets another version next time.",
        "{count} streams keep playing because their apps can't switch mid-play; they get another version next time.",
      ),
    );
  if (r.keptNoAlternate)
    parts.push(
      tn(
        r.keptNoAlternate,
        "No other version yet, so {count} stream keeps playing.",
        "No other version yet, so {count} streams keep playing.",
      ),
    );
  if (r.switching)
    parts.push(
      tn(r.switching, "{count} stream is still switching.", "{count} streams are still switching."),
    );
  if (!parts.length) parts.push(t("Nobody was playing it. The next Play picks another version."));
  return parts.join(" ");
}

/** A reason picker shared by the owner's dialog and the viewer's report. */
export function ReasonPicker({
  value,
  onChange,
  name,
}: {
  value: BadReleaseReason | "";
  onChange: (reason: BadReleaseReason) => void;
  name: string;
}) {
  return (
    <fieldset className="space-y-1.5">
      <legend className="mb-1 text-xs font-medium text-fg">{t("Reason")}</legend>
      {BAD_RELEASE_REASONS.map((reason) => (
        <label key={reason} className="flex cursor-pointer items-center gap-2 text-sm text-fg">
          <input
            type="radio"
            name={name}
            value={reason}
            checked={value === reason}
            onChange={() => onChange(reason)}
          />
          {badReleaseReasonLabel(reason)}
        </label>
      ))}
    </fieldset>
  );
}

export function NoteField({
  value,
  onChange,
}: {
  value: string;
  onChange: (value: string) => void;
}) {
  const id = useId();
  return (
    <div className="space-y-1">
      <label htmlFor={id} className="text-xs font-medium text-fg">
        {t("Note")} <span className="font-normal text-fg-muted">({t("Optional")})</span>
      </label>
      <Textarea
        id={id}
        rows={2}
        maxLength={MAX_RELEASE_NOTE}
        value={value}
        onChange={(e) => onChange(e.target.value)}
      />
      <p className="text-right text-[11px] tabular-nums text-fg-subtle">
        {value.length}/{MAX_RELEASE_NOTE}
      </p>
    </div>
  );
}

/**
 * The owner's one-click confirm: the release, an optional reason, and what
 * happens to the viewers on it. Blocking is undone on the Blocklist page.
 */
export function BadReleaseDialog({
  target,
  onClose,
  onDone,
}: {
  target: BadReleaseTarget | null;
  onClose: () => void;
  onDone?: (result: BadReleaseResult) => void;
}) {
  const name = useId();
  const [reason, setReason] = useState<BadReleaseReason | "">("");
  const [note, setNote] = useState("");
  const [busy, setBusy] = useState(false);
  const close = () => {
    if (busy) return;
    setReason("");
    setNote("");
    onClose();
  };
  const confirm = async () => {
    if (!target) return;
    setBusy(true);
    try {
      const result = await blockBadRelease(target, reason, note);
      toast.success(t("Release blocked"), { description: badReleaseSummary(result) });
      setReason("");
      setNote("");
      onDone?.(result);
      onClose();
    } catch (e) {
      toast.error(t("Couldn't block the release"), { description: errorMessage(e) });
    } finally {
      setBusy(false);
    }
  };
  return (
    <Dialog
      open={target !== null}
      onClose={close}
      size="sm"
      title={t("Block this release?")}
      footer={
        <>
          <Button variant="outline" disabled={busy} onClick={close}>
            {t("Cancel")}
          </Button>
          <Button variant="destructive" disabled={busy} onClick={() => void confirm()}>
            <Ban size={13} /> {t("Block and find another")}
          </Button>
        </>
      }
    >
      <div className="space-y-4">
        <div className="min-w-0 space-y-1">
          {target?.title ? <p className="text-sm font-medium text-fg">{target.title}</p> : null}
          <p className="break-all font-mono text-xs text-fg-muted">
            {target?.releaseName || target?.releaseId}
          </p>
        </div>
        <ReasonPicker value={reason} onChange={setReason} name={name} />
        <NoteField value={note} onChange={setNote} />
        <div className="space-y-1 text-xs text-fg-muted">
          <p>{t("Viewers on this release switch to another version.")}</p>
          <p>{t("You can undo this on the Blocklist page.")}</p>
        </div>
      </div>
    </Dialog>
  );
}

/** One dialog per page: open it with a release, render `dialog` once. */
export function useBadRelease(onDone?: (result: BadReleaseResult) => void): {
  open: (target: BadReleaseTarget) => void;
  dialog: ReactNode;
} {
  const [target, setTarget] = useState<BadReleaseTarget | null>(null);
  return {
    open: setTarget,
    dialog: <BadReleaseDialog target={target} onClose={() => setTarget(null)} onDone={onDone} />,
  };
}

/** The small "Bad release" button on streams and plays. */
export function BadReleaseButton({
  onClick,
  className,
}: {
  onClick: () => void;
  className?: string;
}) {
  return (
    <Button
      variant="outline"
      size="sm"
      className={className}
      onClick={(e) => {
        e.stopPropagation();
        onClick();
      }}
    >
      <Ban size={13} /> {t("Bad release")}
    </Button>
  );
}
