import {
  Badge,
  Button,
  Label,
  Select,
  SettingsSection,
  Textarea,
  toast,
} from "@braedonsaunders/appkit-ui";
import { Drawer } from "../../components/Drawer";
import { useCallback, useEffect, useState } from "react";
import { t } from "../../i18n";
import { formatDateTime, isPlainObject } from "../../lib/format";
import { reportReasonLabel, reportReasons } from "../../lib/report-reasons";

type Play = {
  playId: string;
  title: string;
  started: number;
  releaseName?: string;
  reported: boolean;
};

function isReportablePlay(value: unknown): value is Play {
  return (
    isPlainObject(value) &&
    typeof value.playId === "string" &&
    value.playId.length > 0 &&
    typeof value.title === "string" &&
    typeof value.started === "number" &&
    Number.isFinite(new Date(value.started * 1000).getTime()) &&
    typeof value.reported === "boolean" &&
    (value.releaseName === undefined || typeof value.releaseName === "string")
  );
}

const REPORTS = "/ether/api/me/reports";

/** The last plays are on the page itself; one of them opens to say what was wrong. */
export function ReportProblem({ token }: { token: string }) {
  const [plays, setPlays] = useState<Play[] | null>(null);
  const [loadFailed, setLoadFailed] = useState(false);
  const [play, setPlay] = useState<Play | null>(null);
  const [error, setError] = useState("");
  const [reason, setReason] = useState("");
  const [note, setNote] = useState("");
  const [sending, setSending] = useState(false);

  const load = useCallback(async () => {
    setLoadFailed(false);
    try {
      const response = await fetch(REPORTS, { headers: { Authorization: `Bearer ${token}` } });
      if (!response.ok) throw new Error();
      const data: unknown = await response.json();
      if (
        !isPlainObject(data) ||
        !Array.isArray(data.plays) ||
        !data.plays.every(isReportablePlay)
      ) {
        throw new Error("Invalid recent plays response");
      }
      setPlays(data.plays);
    } catch {
      setLoadFailed(true);
    }
  }, [token]);
  useEffect(() => {
    void load();
  }, [load]);

  async function send() {
    if (!play || !reason || sending) return;
    setSending(true);
    setError("");
    try {
      const response = await fetch(REPORTS, {
        method: "POST",
        headers: {
          Authorization: `Bearer ${token}`,
          "Content-Type": "application/json",
          "X-Ether-Request": "1",
        },
        body: JSON.stringify({ playId: play.playId, reason, note }),
      });
      if (!response.ok) {
        if (response.status === 409) setError(t("You already reported this copy."));
        else if (response.status === 429)
          setError(t("You've sent ten reports today. Try again tomorrow."));
        else if (response.status === 404) setError(t("That play isn't in your recent history."));
        else setError(t("Your report couldn't be sent. Try again."));
        return;
      }
      toast.success(t("Report sent"));
      setPlay(null);
      void load();
    } catch {
      setError(t("Your report couldn't be sent. Try again."));
    } finally {
      setSending(false);
    }
  }

  return (
    <>
      <SettingsSection title={t("Report a problem")}>
        {loadFailed ? (
          <div className="space-y-3 px-5 py-4">
            <p role="alert" className="text-sm text-danger">
              {t("Couldn't load your recent plays.")}
            </p>
            <Button variant="outline" size="sm" onClick={() => void load()}>
              {t("Try again")}
            </Button>
          </div>
        ) : plays?.length ? (
          <ul className="divide-y divide-border">
            {plays.map((recent) => (
              <li
                key={recent.playId}
                className="flex flex-wrap items-center justify-between gap-3 px-5 py-3"
              >
                <div className="min-w-0 flex-[1_1_9rem] [overflow-wrap:anywhere]">
                  <p className="text-sm font-medium text-fg">{recent.title}</p>
                  <p className="text-sm text-fg-muted">
                    {formatDateTime(new Date(recent.started * 1000))}
                  </p>
                </div>
                {recent.reported ? (
                  <Badge variant="secondary">{t("Reported")}</Badge>
                ) : (
                  <Button
                    variant="outline"
                    size="sm"
                    aria-label={t("Report {title}", { title: recent.title })}
                    onClick={() => {
                      setPlay(recent);
                      setReason("");
                      setNote("");
                      setError("");
                    }}
                  >
                    {t("Report")}
                  </Button>
                )}
              </li>
            ))}
          </ul>
        ) : (
          <p role="status" className="px-5 py-4 text-sm text-fg-muted">
            {plays ? t("No recent plays") : t("Loading…")}
          </p>
        )}
      </SettingsSection>
      <Drawer
        open={Boolean(play)}
        size="md"
        title={t("Report a problem")}
        onClose={() => {
          if (!sending) setPlay(null);
        }}
        footer={
          <>
            <Button variant="outline" disabled={sending} onClick={() => setPlay(null)}>
              {t("Cancel")}
            </Button>
            <Button disabled={sending || !reason} onClick={() => void send()}>
              {t("Send report")}
            </Button>
          </>
        }
      >
        {play ? (
          <div className="space-y-4">
            <div>
              <h3 className="font-semibold">{play.title}</h3>
              {play.releaseName ? (
                <p className="break-words text-sm text-fg-muted">{play.releaseName}</p>
              ) : null}
            </div>
            <div className="space-y-1">
              <Label htmlFor="release-report-reason">{t("Reason")}</Label>
              <Select
                id="release-report-reason"
                value={reason}
                onChange={(event) => setReason(event.target.value)}
              >
                <option value="" disabled>
                  {t("Choose a reason")}
                </option>
                {reportReasons.map((option) => (
                  <option key={option} value={option}>
                    {reportReasonLabel(option)}
                  </option>
                ))}
              </Select>
            </div>
            <div className="space-y-1">
              <Label htmlFor="release-report-note">{t("Note (optional)")}</Label>
              <Textarea
                id="release-report-note"
                value={note}
                maxLength={280}
                rows={3}
                onChange={(event) => setNote(event.target.value)}
              />
            </div>
            {error ? (
              <p role="alert" className="text-sm text-destructive">
                {error}
              </p>
            ) : null}
          </div>
        ) : null}
      </Drawer>
    </>
  );
}
