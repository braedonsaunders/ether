import { Badge, Button, Select, SettingsSection, toast } from "@braedonsaunders/appkit-ui";
import { MessageSquare } from "lucide-react";
import { useCallback, useEffect, useState } from "react";
import { SettingsRow } from "../../components/SettingsRow";
import { t } from "../../i18n";
import { RATING_LEVELS } from "../../lib/contentRatings";
import { formatMinutes, parseTime } from "../../lib/format";
import { normalizePolicy, type SafetyPolicy } from "../viewers/shared";
import {
  BedtimeRows,
  BonusButtons,
  KIDS_AGES,
  LimitMessageRows,
  PlayerMessageDialog,
  reportMessage,
  WatchTimeRows,
  WeekendRow,
  watchSummary,
  type MessageResult,
  type WatchStatus,
} from "../viewers/KidsAccount";

// "My kids" on /ether/me: the Kids accounts the server owner linked to the
// signed-in viewer as their parent. A parent sees today's watch time and
// what a kid is watching, adds bonus time, messages the kid's streams and
// changes watch time, bedtime, messages, the age group and the rating
// within the kids range. Libraries, tags and the Kids switch stay with the
// owner. Served by /api/me/kids, which checks the link on every call.

type KidStream = { title: string; state: string; app?: string; device?: string };

export type MyKid = {
  id: number;
  name: string;
  age: string;
  rating: string;
  watch?: WatchStatus;
  playing: KidStream[];
};

type ParentPolicy = Pick<
  SafetyPolicy,
  | "dailyMinutesSchoolDay"
  | "dailyMinutesWeekend"
  | "weekend"
  | "episodesInARow"
  | "bedtime"
  | "stopAtBedtime"
  | "limitWarnings"
  | "limitWarningsOff"
  | "bedtimeStopMessage"
  | "limitStopMessage"
  | "pausedStopMinutes"
> & { kidsAge: string; maxContentRating: string };

type PolicyReply = {
  id: number;
  name: string;
  policy: ParentPolicy;
  timezone: string;
  /** The owner limits the kid to allowed hours, so a parent can't add a bedtime. */
  allowedHours: boolean;
};

type Draft = SafetyPolicy & { kidsAge: string; maxContentRating: string };

/** The fields a parent saves with the Save button; the age group applies at once. */
const EDITABLE = [
  "dailyMinutesSchoolDay",
  "dailyMinutesWeekend",
  "weekend",
  "episodesInARow",
  "bedtime",
  "stopAtBedtime",
  "limitWarnings",
  "limitWarningsOff",
  "bedtimeStopMessage",
  "limitStopMessage",
  "pausedStopMinutes",
  "maxContentRating",
] as const;

/** The ratings a parent may choose: the kids range, G up to PG-13. */
const KIDS_RATINGS = ["G", "PG", "PG-13"];

async function call<T>(token: string, path: string, method?: "PUT" | "POST", body?: unknown) {
  const res = await fetch(`/ether/api/me/kids${path}`, {
    method: method ?? "GET",
    headers: {
      Authorization: `Bearer ${token}`,
      ...(body === undefined ? {} : { "Content-Type": "application/json", "X-Ether-Request": "1" }),
    },
    ...(body === undefined ? {} : { body: JSON.stringify(body) }),
  });
  const text = await res.text();
  const data = text ? (JSON.parse(text) as { error?: { message?: string } }) : null;
  if (!res.ok) {
    throw new Error(data?.error?.message || t("The request could not be completed. Try again."));
  }
  return data as T;
}

const errorText = (e: unknown) =>
  e instanceof Error ? e.message : t("The request could not be completed. Try again.");

function toDraft(reply: PolicyReply): Draft {
  const { policy } = reply;
  return {
    ...normalizePolicy({
      ...policy,
      bedtime: policy.bedtime
        ? { ...policy.bedtime, timezone: policy.bedtime.timezone || reply.timezone }
        : null,
      timezone: reply.timezone,
    }),
    kidsAge: policy.kidsAge,
    maxContentRating: policy.maxContentRating,
  };
}

/** The fields that differ between saved and draft, as the PUT sends them. */
function changes(saved: Draft, draft: Draft): Partial<ParentPolicy> {
  const out: Record<string, unknown> = {};
  for (const key of EDITABLE) {
    const a = saved[key] ?? null;
    const b = draft[key] ?? null;
    if (JSON.stringify(a) !== JSON.stringify(b)) out[key] = b;
  }
  return out as Partial<ParentPolicy>;
}

const clockOf = (s: string | undefined) => {
  const d = parseTime(s);
  return d ? d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" }) : "";
};

/** One kid's editable settings, saved with one button. */
function KidSettings({
  token,
  kidId,
  onSaved,
}: {
  token: string;
  kidId: number;
  onSaved: () => void;
}) {
  const [reply, setReply] = useState<PolicyReply | null>(null);
  const [draft, setDraft] = useState<Draft | null>(null);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    let active = true;
    call<PolicyReply>(token, `/${kidId}/policy`)
      .then((r) => {
        if (!active) return;
        setReply(r);
        setDraft(toDraft(r));
      })
      .catch((e) => active && setError(errorText(e)));
    return () => {
      active = false;
    };
  }, [token, kidId]);

  if (error) return <p className="px-1 text-sm text-danger">{error}</p>;
  if (!reply || !draft) return <p role="status">{t("Loading…")}</p>;
  const saved = toDraft(reply);
  const edits = changes(saved, draft);
  const dirty = Object.keys(edits).length > 0;
  const patch = (p: Partial<Draft>) => setDraft((d) => (d ? { ...d, ...p } : d));
  const save = async (body: Partial<ParentPolicy>) => {
    setSaving(true);
    try {
      const next = await call<PolicyReply>(token, `/${kidId}/policy`, "PUT", body);
      setReply(next);
      setDraft(toDraft(next));
      toast.success(t("Changes saved"));
      onSaved();
    } catch (e) {
      toast.error(errorText(e));
    } finally {
      setSaving(false);
    }
  };
  return (
    <div className="rounded-lg border border-border">
      <SettingsRow
        title={t("Age group")}
        description={dirty ? t("Save or discard your changes first.") : undefined}
        control={
          <Select
            className="w-36"
            aria-label={t("Age group")}
            value={draft.kidsAge}
            disabled={dirty || saving}
            onChange={(e) => void save({ kidsAge: e.currentTarget.value })}
          >
            {KIDS_AGES.map((o) => (
              <option key={o.value} value={o.value}>
                {o.label}
              </option>
            ))}
          </Select>
        }
      />
      <SettingsRow
        title={t("Content rating limit")}
        description={t("From G up to PG-13. Only the server owner can allow more.")}
        control={
          <Select
            className="w-60"
            aria-label={t("Content rating limit")}
            value={draft.maxContentRating}
            onChange={(e) => patch({ maxContentRating: e.currentTarget.value })}
          >
            {RATING_LEVELS.filter((l) => KIDS_RATINGS.includes(l.value)).map((l) => (
              <option key={l.value} value={l.value}>
                {t("{labels} ({name})", { labels: l.labels, name: l.name })}
              </option>
            ))}
          </Select>
        }
      />
      <WeekendRow policy={draft} onChange={patch} />
      <WatchTimeRows
        viewerId={kidId}
        policy={draft}
        watch={undefined}
        onChange={patch}
        onWatch={() => undefined}
      />
      {reply.allowedHours && !draft.bedtime ? (
        <SettingsRow
          title={t("Bedtime")}
          description={t(
            "The server owner set allowed hours for this kid, so bedtime stays with them.",
          )}
          control={null}
        />
      ) : (
        <BedtimeRows policy={draft} onChange={patch} />
      )}
      <LimitMessageRows policy={draft} onChange={patch} />
      <div className="flex justify-end gap-2 px-5 py-3">
        <Button variant="outline" disabled={!dirty || saving} onClick={() => setDraft(saved)}>
          {t("Discard")}
        </Button>
        <Button disabled={!dirty || saving} onClick={() => void save(edits)}>
          {saving ? t("Saving…") : t("Save")}
        </Button>
      </div>
    </div>
  );
}

/** One kid: today, the actions, and the settings behind a button. */
function KidCard({
  token,
  kid,
  onKid,
  reload,
}: {
  token: string;
  kid: MyKid;
  onKid: (next: MyKid) => void;
  reload: () => void;
}) {
  const [busy, setBusy] = useState(false);
  const [messaging, setMessaging] = useState(false);
  const [editing, setEditing] = useState(false);
  const watch = kid.watch;
  const age = KIDS_AGES.find((a) => a.value === kid.age)?.label;
  const bonus = async (minutes: number) => {
    setBusy(true);
    try {
      const next = await call<WatchStatus>(token, `/${kid.id}/bonus`, "POST", { minutes });
      onKid({ ...kid, watch: next });
      toast.success(t("Added {time} for today", { time: formatMinutes(minutes) }));
    } catch (e) {
      toast.error(errorText(e));
    } finally {
      setBusy(false);
    }
  };
  const message = async (text: string, stop: boolean) => {
    try {
      const r = await call<MessageResult>(token, `/${kid.id}/message`, "POST", {
        message: text,
        stop,
      });
      if (stop) reload();
      return reportMessage(r, stop);
    } catch (e) {
      toast.error(errorText(e));
      return false;
    }
  };
  return (
    <div className="space-y-3 px-5 py-4" data-kid={kid.id}>
      <div className="flex flex-wrap items-center gap-2">
        <h3 className="text-sm font-semibold text-fg">{kid.name}</h3>
        {age ? <Badge variant="info">{age}</Badge> : null}
      </div>
      <div className="space-y-1 text-sm">
        {watch ? <p>{watchSummary(watch)}</p> : null}
        {watch?.episodesInARow ? (
          <p className="text-fg-muted">
            {watch.inARowReached && watch.breakUntil
              ? t("Episodes in a row reached. Break until {time}.", {
                  time: clockOf(watch.breakUntil),
                })
              : t("{count} of {limit} episodes in a row.", {
                  count: watch.sittingItems,
                  limit: watch.episodesInARow,
                })}
          </p>
        ) : null}
        {kid.playing.length ? (
          <ul className="space-y-0.5">
            {kid.playing.map((s, i) => (
              <li key={i}>
                {t("Watching now: {title}", { title: s.title || s.app || "?" })}
                {s.state === "paused" ? (
                  <span className="text-fg-muted"> · {t("Paused")}</span>
                ) : null}
              </li>
            ))}
          </ul>
        ) : (
          <p className="text-fg-muted">{t("Not watching anything right now.")}</p>
        )}
      </div>
      <div className="flex flex-wrap gap-2">
        {watch?.limited ? <BonusButtons busy={busy} onBonus={(m) => void bonus(m)} /> : null}
        <Button size="sm" variant="outline" onClick={() => setMessaging(true)}>
          <MessageSquare size={13} /> {t("Send message")}
        </Button>
        <Button
          size="sm"
          variant="ghost"
          aria-expanded={editing}
          onClick={() => setEditing((e) => !e)}
        >
          {editing ? t("Hide settings") : t("Change settings")}
        </Button>
      </div>
      {watch?.limited ? (
        <p className="text-xs text-fg-muted">
          {t("Bonus time ends at midnight ({zone}).", { zone: watch.timezone })}
        </p>
      ) : null}
      {editing ? <KidSettings token={token} kidId={kid.id} onSaved={reload} /> : null}
      <PlayerMessageDialog
        open={messaging}
        title={t("Message {name}'s streams", { name: kid.name })}
        plex
        onClose={() => setMessaging(false)}
        onSend={message}
      />
    </div>
  );
}

/** "My kids" on /ether/me. Only a viewer with at least one linked kid sees it. */
export function MyKids({ token }: { token: string }) {
  const [kids, setKids] = useState<MyKid[] | null>(null);
  const load = useCallback(
    () =>
      call<{ kids?: unknown }>(token, "").then((r) =>
        Array.isArray(r?.kids) ? (r.kids as MyKid[]) : [],
      ),
    [token],
  );
  useEffect(() => {
    let active = true;
    setKids(null);
    load()
      .then((next) => active && setKids(next))
      .catch(() => {
        // Keep the portal clean when the section is unavailable.
      });
    return () => {
      active = false;
    };
  }, [load]);
  const reload = useCallback(() => {
    void load()
      .then(setKids)
      .catch(() => undefined);
  }, [load]);

  if (!kids || kids.length === 0) return null;
  return (
    <SettingsSection
      title={t("My kids")}
      description={t(
        "The server owner made you a parent of these kids. Change their watch time, bedtime and messages here.",
      )}
    >
      <div className="divide-y divide-border">
        {kids.map((kid) => (
          <KidCard
            key={kid.id}
            token={token}
            kid={kid}
            onKid={(next) =>
              setKids((all) => (all ?? []).map((k) => (k.id === next.id ? next : k)))
            }
            reload={reload}
          />
        ))}
      </div>
    </SettingsSection>
  );
}
