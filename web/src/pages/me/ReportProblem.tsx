import { Badge, Button, Dialog, SettingsSection, toast } from "@braedonsaunders/appkit-ui";
import { Flag } from "lucide-react";
import { useCallback, useEffect, useId, useState } from "react";
import { getLocale, t } from "../../i18n";
import { NoteField, ReasonPicker, type BadReleaseReason } from "../activity/BadRelease";

export interface ReportablePlay {
  playId: string;
  title: string;
  started: number;
  releaseName?: string;
  reported: boolean;
}

interface ReportablePlays {
  plays: ReportablePlay[];
}

function headers(token: string, json = false): HeadersInit {
  return {
    ...(token ? { Authorization: `Bearer ${token}` } : {}),
    ...(json ? { "Content-Type": "application/json", "X-Ether-Request": "1" } : {}),
  };
}

async function loadPlays(token: string): Promise<ReportablePlay[] | null> {
  const res = await fetch("/ether/api/me/reports", { headers: headers(token) });
  if (!res.ok) return null;
  const data = (await res.json()) as ReportablePlays | null;
  return Array.isArray(data?.plays) ? data.plays : [];
}

function reportError(status: number, code: string): string {
  if (code === "already_reported") return t("You already reported this version.");
  if (code === "rate_limited") return t("You've sent a lot of reports today. Try again tomorrow.");
  if (status === 404) return t("That play isn't in your history any more.");
  return t("Your report couldn't be sent. Try again.");
}

/**
 * "Report a problem": a viewer flags the version one of their recent plays
 * used. It only tells the owner; nothing changes until the owner acts.
 */
export function ReportProblem({ token }: { token: string }) {
  const [plays, setPlays] = useState<ReportablePlay[] | null>(null);
  const [target, setTarget] = useState<ReportablePlay | null>(null);
  const reload = useCallback(async () => {
    try {
      setPlays(await loadPlays(token));
    } catch {
      setPlays(null);
    }
  }, [token]);

  useEffect(() => {
    setPlays(null);
    void reload();
  }, [reload]);

  if (plays === null) return null;
  return (
    <SettingsSection
      title={t("Report a problem")}
      description={t(
        "The server owner checks reports. Reporting doesn't change anything by itself.",
      )}
    >
      <div className="px-5 py-4">
        {plays.length === 0 ? (
          <p className="text-sm text-fg-muted">{t("Your recent plays show up here.")}</p>
        ) : (
          <ul className="space-y-2">
            {plays.map((play) => (
              <li
                key={play.playId}
                className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-border px-3 py-2 text-sm text-fg"
              >
                <span className="min-w-0 flex-1">
                  <span className="block truncate font-medium">{play.title}</span>
                  <span className="block truncate text-xs text-fg-muted">
                    {new Date(play.started * 1000).toLocaleString(getLocale())}
                    {play.releaseName ? ` · ${play.releaseName}` : ""}
                  </span>
                </span>
                {play.reported ? (
                  <Badge variant="secondary">{t("Reported")}</Badge>
                ) : (
                  <Button variant="outline" size="sm" onClick={() => setTarget(play)}>
                    <Flag size={13} /> {t("Report")}
                  </Button>
                )}
              </li>
            ))}
          </ul>
        )}
      </div>
      <ReportDialog
        token={token}
        play={target}
        onClose={() => setTarget(null)}
        onSent={() => void reload()}
      />
    </SettingsSection>
  );
}

function ReportDialog({
  token,
  play,
  onClose,
  onSent,
}: {
  token: string;
  play: ReportablePlay | null;
  onClose: () => void;
  onSent: () => void;
}) {
  const name = useId();
  const [reason, setReason] = useState<BadReleaseReason | "">("");
  const [note, setNote] = useState("");
  const [busy, setBusy] = useState(false);
  const reset = () => {
    setReason("");
    setNote("");
  };
  const close = () => {
    if (busy) return;
    reset();
    onClose();
  };
  const send = async () => {
    if (!play || !reason) return;
    setBusy(true);
    try {
      const res = await fetch("/ether/api/me/reports", {
        method: "POST",
        headers: headers(token, true),
        body: JSON.stringify({ playId: play.playId, reason, note: note.trim() }),
      });
      if (!res.ok) {
        const data = (await res.json().catch(() => null)) as { error?: { code?: string } } | null;
        toast.error(reportError(res.status, data?.error?.code ?? ""));
        if (res.status === 409) onSent();
        return;
      }
      toast.success(t("Report sent. The server owner will take a look."));
      reset();
      onSent();
      onClose();
    } catch {
      toast.error(reportError(0, ""));
    } finally {
      setBusy(false);
    }
  };
  return (
    <Dialog
      open={play !== null}
      onClose={close}
      size="sm"
      title={t("Report a problem")}
      footer={
        <>
          <Button variant="outline" disabled={busy} onClick={close}>
            {t("Cancel")}
          </Button>
          <Button disabled={busy || !reason} onClick={() => void send()}>
            {t("Send report")}
          </Button>
        </>
      }
    >
      <div className="space-y-4">
        <div className="min-w-0 space-y-1">
          <p className="text-sm font-medium text-fg">{play?.title}</p>
          {play?.releaseName ? (
            <p className="break-all font-mono text-xs text-fg-muted">{play.releaseName}</p>
          ) : null}
        </div>
        <ReasonPicker value={reason} onChange={setReason} name={name} />
        <NoteField value={note} onChange={setNote} />
        <p className="text-xs text-fg-muted">
          {t("The server owner checks reports. Reporting doesn't change anything by itself.")}
        </p>
      </div>
    </Dialog>
  );
}
