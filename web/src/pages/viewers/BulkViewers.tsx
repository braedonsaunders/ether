import { Button, confirmDialog, toast } from "@braedonsaunders/appkit-ui";
import { Copy, LogOut, PauseCircle, PlayCircle, X } from "lucide-react";
import { useEffect, useState } from "react";
import { Drawer } from "../../components/Drawer";
import { viewerName } from "../../components/pickers";
import { ResponsiveActions } from "../../components/ResponsiveActions";
import { t, tn } from "../../i18n";
import { api, apiFetch, errorMessage } from "../../lib/api";
import type { Viewer } from "../../lib/contract";
import { readViewerSettings, writeViewerSettings } from "./copySettings";
import { lifecycleOf } from "./lifecycle";

type Failure = { name: string; error: string };

/** Runs one action per viewer, one after another, and reports how it went. */
async function runForEach(
  targets: Viewer[],
  action: (viewer: Viewer) => Promise<void>,
  progress?: (done: number) => void,
): Promise<Failure[]> {
  const failures: Failure[] = [];
  for (const [i, viewer] of targets.entries()) {
    try {
      await action(viewer);
    } catch (err) {
      failures.push({ name: viewerName(viewer), error: errorMessage(err) });
    }
    progress?.(i + 1);
  }
  return failures;
}

function reportResult(done: string, failures: Failure[], total: number) {
  if (failures.length === 0) {
    toast.success(done);
    return;
  }
  toast.error(
    t("{failed} of {total} viewers weren't changed", { failed: failures.length, total }),
    {
      description: failures.map((f) => `${f.name}: ${f.error}`).join("\n"),
    },
  );
}

/**
 * The page header's actions while viewers are checked on the People list: copy one viewer's
 * settings onto all of them, pause or resume their access, or sign them out
 * everywhere. Each runs for one viewer at a time and lists any that failed.
 */
export function BulkViewerBar({
  selected,
  onClear,
  onChange,
}: {
  selected: Viewer[];
  onClear: () => void;
  onChange: () => void;
}) {
  const [copying, setCopying] = useState(false);
  const [busy, setBusy] = useState(false);
  const pausable = selected.filter((v) => {
    const life = lifecycleOf(v);
    return life.canPause && !life.paused;
  });
  const resumable = selected.filter((v) => lifecycleOf(v).paused);

  async function setPaused(paused: boolean) {
    const targets = paused ? pausable : resumable;
    const ok = await confirmDialog({
      title: paused
        ? tn(
            targets.length,
            "Pause access for {count} viewer?",
            "Pause access for {count} viewers?",
          )
        : tn(
            targets.length,
            "Resume access for {count} viewer?",
            "Resume access for {count} viewers?",
          ),
      message: paused
        ? t("They keep their history, Home and settings, but can't watch until you resume access.")
        : t("They can sign in and watch again."),
      confirmLabel: paused ? t("Pause access") : t("Resume access"),
    });
    if (!ok) return;
    setBusy(true);
    const failures = await runForEach(targets, (v) =>
      apiFetch(`/users/${v.id}/${paused ? "pause" : "resume"}`, {
        method: "POST",
        body: JSON.stringify({}),
      }).then(() => undefined),
    );
    setBusy(false);
    reportResult(paused ? t("Access paused") : t("Access resumed"), failures, targets.length);
    onChange();
  }

  async function signOut() {
    const ok = await confirmDialog({
      title: tn(
        selected.length,
        "Sign {count} viewer out everywhere?",
        "Sign {count} viewers out everywhere?",
      ),
      message: t("This signs them out of every app and device. They can sign in again."),
      confirmLabel: t("Sign out everywhere"),
    });
    if (!ok) return;
    setBusy(true);
    const failures = await runForEach(selected, (v) =>
      apiFetch(`/users/${v.id}/signout`, { method: "POST", body: JSON.stringify({}) }).then(
        () => undefined,
      ),
    );
    setBusy(false);
    reportResult(t("Signed out everywhere"), failures, selected.length);
  }

  // Beside the page's tabs there is room for all of these on a wide screen only;
  // elsewhere they wait in a menu, so the header keeps its height and the list its place.
  const actions = [
    {
      key: "copy",
      label: t("Copy settings from…"),
      icon: Copy,
      disabled: busy,
      onSelect: () => setCopying(true),
    },
    ...(pausable.length > 0
      ? [
          {
            key: "pause",
            label: t("Pause access"),
            icon: PauseCircle,
            disabled: busy,
            onSelect: () => void setPaused(true),
          },
        ]
      : []),
    ...(resumable.length > 0
      ? [
          {
            key: "resume",
            label: t("Resume access"),
            icon: PlayCircle,
            disabled: busy,
            onSelect: () => void setPaused(false),
          },
        ]
      : []),
    {
      key: "signout",
      label: t("Sign out everywhere"),
      icon: LogOut,
      disabled: busy,
      onSelect: () => void signOut(),
    },
  ];
  return (
    <div role="region" aria-label={t("Selected viewers")} className="flex items-center gap-2">
      <span className="whitespace-nowrap text-sm font-medium text-fg">
        {tn(selected.length, "{count} viewer selected", "{count} viewers selected")}
      </span>
      <ResponsiveActions
        breakpoint="2xl"
        primary={
          <Button size="sm" variant="ghost" disabled={busy} onClick={onClear}>
            <X size={14} /> {t("Clear selection")}
          </Button>
        }
        secondary={actions.map(({ key, label, icon: Icon, disabled, onSelect }) => (
          <Button key={key} size="sm" variant="outline" disabled={disabled} onClick={onSelect}>
            <Icon size={14} /> {label}
          </Button>
        ))}
        menuItems={actions}
      />
      <BulkCopySettingsDrawer
        open={copying}
        targets={selected}
        onClose={() => setCopying(false)}
        onDone={onChange}
      />
    </div>
  );
}

/** Copies one viewer's settings onto every selected viewer. */
function BulkCopySettingsDrawer({
  open,
  targets,
  onClose,
  onDone,
}: {
  open: boolean;
  targets: Viewer[];
  onClose: () => void;
  onDone: () => void;
}) {
  const [viewers, setViewers] = useState<Viewer[] | null>(null);
  const [loadError, setLoadError] = useState("");
  const [from, setFrom] = useState<number | null>(null);
  const [progress, setProgress] = useState("");
  const [busy, setBusy] = useState(false);
  useEffect(() => {
    if (!open) return;
    setFrom(null);
    setProgress("");
    setLoadError("");
    let live = true;
    api
      .viewers()
      .then((all) => live && setViewers(all))
      .catch((err: unknown) => live && setLoadError(errorMessage(err)));
    return () => {
      live = false;
    };
  }, [open]);
  const targetIds = new Set(targets.map((v) => v.id));
  const choices = (viewers ?? []).filter((v) => !targetIds.has(v.id));
  const source = choices.find((v) => v.id === from);

  async function submit() {
    if (!source) return;
    const ok = await confirmDialog({
      title: tn(
        targets.length,
        "Copy {source}'s settings to {count} viewer?",
        "Copy {source}'s settings to {count} viewers?",
        { source: viewerName(source) },
      ),
      message: t(
        "Their stream limit, rating limit, libraries, parental controls, audio and subtitle choices and Live TV access are replaced with {source}'s.",
        { source: viewerName(source) },
      ),
      confirmLabel: t("Copy settings"),
    });
    if (!ok) return;
    setBusy(true);
    try {
      const template = await readViewerSettings(source.id);
      const failures = await runForEach(
        targets,
        (v) => writeViewerSettings(v.id, template),
        (done) => setProgress(t("{done} of {total}", { done, total: targets.length })),
      );
      reportResult(t("Settings copied"), failures, targets.length);
      onDone();
      onClose();
    } catch (err) {
      setProgress("");
      setLoadError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Drawer open={open} onClose={onClose} title={t("Copy settings from another viewer")}>
      <div className="space-y-4">
        <p className="text-sm text-fg-muted">
          {tn(
            targets.length,
            "Pick a viewer to use as the template. Their stream limit, rating limit, allowed libraries, parental controls, audio and subtitle choices and Live TV access are copied to the {count} selected viewer. Sign-in, watch history and taste stay as they are.",
            "Pick a viewer to use as the template. Their stream limit, rating limit, allowed libraries, parental controls, audio and subtitle choices and Live TV access are copied to the {count} selected viewers. Sign-in, watch history and taste stay as they are.",
          )}
        </p>
        <div role="radiogroup" aria-label={t("Copy from")}>
          {!viewers && !loadError ? (
            <p className="text-sm text-fg-muted">{t("Loading viewers")}</p>
          ) : choices.length === 0 && viewers ? (
            <p className="text-sm text-fg-muted">{t("There is no other viewer to copy from.")}</p>
          ) : (
            <ul className="divide-y divide-border rounded-xl border border-border">
              {choices.map((v) => (
                <li key={v.id}>
                  <button
                    type="button"
                    role="radio"
                    aria-checked={from === v.id}
                    className={`flex w-full items-center justify-between px-3 py-2 text-left text-sm hover:bg-bg-subtle ${
                      from === v.id ? "bg-bg-subtle" : ""
                    }`}
                    onClick={() => setFrom(v.id)}
                  >
                    <span className="font-medium text-fg">
                      {v.isOwner ? t("You") : viewerName(v)}
                    </span>
                    <span className="text-xs text-fg-muted">{v.username}</span>
                  </button>
                </li>
              ))}
            </ul>
          )}
        </div>
        {loadError ? (
          <p role="alert" className="text-sm text-danger">
            {loadError}
          </p>
        ) : null}
        {progress ? (
          <p role="status" className="text-sm text-fg-muted">
            {progress}
          </p>
        ) : null}
        <div className="flex justify-end gap-2">
          <Button variant="outline" onClick={onClose} disabled={busy}>
            {t("Cancel")}
          </Button>
          <Button onClick={() => void submit()} disabled={!source || busy}>
            {t("Copy settings")}
          </Button>
        </div>
      </div>
    </Drawer>
  );
}
