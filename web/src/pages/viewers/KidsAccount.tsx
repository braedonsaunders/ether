import { DashboardPanel } from "@braedonsaunders/appkit-dashboard/primitives";
import {
  Badge,
  Button,
  Dialog,
  Input,
  SearchSelect,
  Select,
  Switch,
  Textarea,
  toast,
} from "@braedonsaunders/appkit-ui";
import { Hourglass, MessageSquare, Plus, Trash2, X } from "lucide-react";
import { useEffect, useId, useState, type ReactNode } from "react";
import { Link } from "react-router-dom";
import { ChipGroup, NumberInput } from "../../components/fields";
import { SettingsRow } from "../../components/SettingsRow";
import { localized, t } from "../../i18n";
import { searchSelectLabels } from "../../i18n/appkit-labels";
import { apiFetch, errorMessage } from "../../lib/api";
import { formatMinutes, parseTime, unit } from "../../lib/format";
import { useAsync } from "../../lib/hooks";
import type { SafetyPolicy } from "./shared";

// The Kids section of a viewer's page (the kids account switch, watch
// time, warnings and the paused stop), today's watch time, and owner
// messages to a viewer's players. Served by /safety/viewers on the server.

export type KidsStatus = {
  /** "kids" while all four kids settings hold; anything else is a normal account. */
  state: "kids" | "off";
  checks: { rating: boolean; noAdult: boolean; tag: boolean; library: boolean };
  kidsLibraries: { id: number; name: string; mediaType: string }[];
  adultLibraries: {
    id: number;
    name: string;
    adult: boolean;
    reason: string;
    detected: boolean;
    marked: boolean;
  }[];
  adultAccess: number[];
  /** The age group the switch fills defaults from: preschool, family or teens. */
  age: string;
};

export type WatchStatus = {
  day: string;
  timezone: string;
  resetsAt: string;
  limitMinutes: number;
  bonusMinutes: number;
  usedSeconds: number;
  leftSeconds: number;
  limited: boolean;
  exhausted: boolean;
  episodesInARow: number;
  sittingItems: number;
  inARowReached: boolean;
  breakUntil?: string;
};

/** One viewer named on a viewer page. */
export type ViewerRef = { id: number; name: string };

export type ViewerSafety = {
  kids: KidsStatus;
  watch?: WatchStatus;
  changes?: string[];
  /** Viewers linked as this Kids account's parents. */
  parents?: ViewerRef[];
  /** Kids this viewer is a parent of. */
  parentOf?: ViewerRef[];
};

export type MessageResult = {
  streams: number;
  shown: number;
  plex: number;
  stopped: number;
};

export const MAX_PLAYER_MESSAGE = 4096;

const KIDS_CHANGED = "ether:kids-accounts-changed";

/** Tell badges on the page that a viewer's limits changed. */
export function notifyKidsChanged() {
  window.dispatchEvent(new Event(KIDS_CHANGED));
}

/** Calls reload whenever a Kids account changes: turning one on can create the Kids libraries. */
export function useOnKidsChanged(reload: () => unknown) {
  useEffect(() => {
    const onChange = () => void reload();
    window.addEventListener(KIDS_CHANGED, onChange);
    return () => window.removeEventListener(KIDS_CHANGED, onChange);
  }, [reload]);
}

/** Viewer ids that are kids accounts, for list and header badges. */
export function useKidsAccounts(): Set<number> {
  const state = useAsync(
    async (signal) =>
      (
        await apiFetch<{ viewers: Record<string, string> }>(`/safety/viewers/status`, {
          signal,
        }).catch(() => ({ viewers: {} as Record<string, string> }))
      ).viewers,
    [],
  );
  useOnKidsChanged(state.reload);
  return new Set(
    Object.entries(state.data ?? {})
      .filter(([, s]) => s === "kids")
      .map(([id]) => Number(id)),
  );
}

export function KidsBadge() {
  return <Badge variant="info">{t("Kids account")}</Badge>;
}

const clockOf = (s: string | undefined) => {
  const d = parseTime(s);
  return d ? d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" }) : "";
};

/** The Kids account switch's age groups: safety.KidsPreset's age bands. */
export const KIDS_AGES = localized(
  () =>
    [
      { value: "preschool", label: t("Ages 2–5") },
      { value: "family", label: t("Ages 6–12") },
      { value: "teens", label: t("Ages 13–17") },
    ] as const,
);

/** The weekend choices: which days use the weekend limit and bedtime. */
export const WEEKENDS = localized(
  () =>
    [
      { value: "sat-sun", label: t("Saturday and Sunday") },
      { value: "fri-sat", label: t("Friday and Saturday") },
    ] as const,
);

/** True when the viewer's weekend is Friday and Saturday. */
export const friSatWeekend = (policy: Pick<SafetyPolicy, "weekend">) =>
  policy.weekend === "fri-sat";

/** The weekend picker: Saturday and Sunday (the default) or Friday and Saturday. */
export function WeekendRow({
  policy,
  onChange,
}: {
  policy: SafetyPolicy;
  onChange: (p: Partial<SafetyPolicy>) => void;
}) {
  return (
    <SettingsRow
      title={t("Weekend")}
      description={t("The days that use the weekend limit, and the nights before them.")}
      control={
        <Select
          className="w-52"
          aria-label={t("Weekend")}
          value={friSatWeekend(policy) ? "fri-sat" : "sat-sun"}
          onChange={(e) =>
            onChange({ weekend: e.currentTarget.value === "fri-sat" ? "fri-sat" : "sat-sun" })
          }
        >
          {WEEKENDS.map((o) => (
            <option key={o.value} value={o.value}>
              {o.label}
            </option>
          ))}
        </Select>
      }
    />
  );
}

/** The bedtime rows' descriptions for the viewer's weekend. */
export function bedtimeNights(policy: Pick<SafetyPolicy, "weekend">) {
  return friSatWeekend(policy)
    ? {
        school: t("Saturday to Wednesday nights."),
        weekend: t("Thursday and Friday nights. Leave empty to use the school-night time."),
      }
    : {
        school: t("Sunday to Thursday nights."),
        weekend: t("Friday and Saturday nights. Leave empty to use the school-night time."),
      };
}

/**
 * The Kids account switch and its age group. Both apply on the server at
 * once, so they wait while the page has unsaved changes.
 */
export function KidsAccountRow({
  viewerId,
  name,
  status,
  dirty,
  hasParents = false,
  onChanged,
}: {
  viewerId: number;
  name: string;
  status: KidsStatus | undefined;
  dirty: boolean;
  /** The Kids account has parents, who lose access while it is off. */
  hasParents?: boolean;
  onChanged: () => void | Promise<void>;
}) {
  const [busy, setBusy] = useState(false);
  const [asking, setAsking] = useState(false);
  const [age, setAge] = useState(status?.age || "family");
  const on = status?.state === "kids";
  useEffect(() => {
    if (status?.age) setAge(status.age);
  }, [status?.age]);

  const send = async (enabled: boolean, undo = false, nextAge = age) => {
    setBusy(true);
    try {
      await apiFetch<ViewerSafety>(`/safety/viewers/${viewerId}/kids`, {
        method: "POST",
        body: JSON.stringify({
          enabled,
          ...(enabled ? { age: nextAge } : { undo }),
          // The weekend and time zone follow the owner's when the viewer has none.
          timeZone: Intl.DateTimeFormat().resolvedOptions().timeZone,
        }),
      });
      toast.success(
        enabled
          ? t("{name} is now a Kids account", { name })
          : t("{name} is now a normal account", { name }),
      );
      setAsking(false);
      notifyKidsChanged();
      await onChanged();
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };
  const pickAge = (next: string) => {
    setAge(next);
    // On a kids account the new group's defaults replace the old group's.
    if (on) void send(true, false, next);
  };

  return (
    <>
      <SettingsRow
        title={
          <span className="inline-flex flex-wrap items-center gap-2">
            {t("Kids account: strict rating, kids tag and Kids label")}
            {on ? <KidsBadge /> : null}
          </span>
        }
        description={
          dirty
            ? t("Save or discard your changes first.")
            : t(
                "Turning it on fills in the settings below for the age group, only where nothing is set. Adult libraries close and the shared Kids libraries open.",
              )
        }
        control={
          <div className="flex max-w-xs flex-col items-end gap-1.5">
            <div className="flex items-center gap-3">
              <Select
                className="w-36"
                aria-label={t("Age group")}
                value={age}
                disabled={!status || dirty || busy}
                onChange={(e) => pickAge(e.currentTarget.value)}
              >
                {KIDS_AGES.map((o) => (
                  <option key={o.value} value={o.value}>
                    {o.label}
                  </option>
                ))}
              </Select>
              <Switch
                checked={on}
                disabled={!status || dirty || busy}
                onChange={(e) => (e.target.checked ? void send(true) : setAsking(true))}
                aria-label={t("Kids account")}
              />
            </div>
            <p className="text-end text-xs text-fg-muted">
              {t(
                "Based on common pediatric guidance (about 1 hour a day for ages 2–5, consistent limits and no screens close to bedtime for older kids). Change anything.",
              )}
            </p>
          </div>
        }
      />
      <Dialog
        open={asking}
        onClose={() => setAsking(false)}
        size="sm"
        title={t("Turn off Kids account?")}
        description={t("{name} becomes a normal account. Adult libraries stay closed either way.", {
          name,
        })}
        footer={
          <>
            <Button variant="outline" disabled={busy} onClick={() => setAsking(false)}>
              {t("Cancel")}
            </Button>
            <Button variant="outline" disabled={busy} onClick={() => void send(false, false)}>
              {t("Keep the other settings")}
            </Button>
            <Button disabled={busy} onClick={() => void send(false, true)}>
              {t("Undo kids settings")}
            </Button>
          </>
        }
      >
        <ul className="list-disc space-y-1 ps-5 text-sm text-fg-muted">
          <li>
            {t(
              "Undo kids settings: removes the kids tag filter, the Kids libraries, and the rating limit, watch time, bedtime, warnings and paused stop still at the age group's defaults.",
            )}
          </li>
          <li>
            {t(
              "Keep the other settings: removes only the kids tag filter. The rating limit, libraries, watch time and bedtime stay.",
            )}
          </li>
          {hasParents ? (
            <li>{t("Parents lose access to {name} while the Kids account is off.", { name })}</li>
          ) : null}
        </ul>
      </Dialog>
    </>
  );
}

/** The library page query that opens its suggested titles. */
export const SUGGEST_PARAM = "suggest";

/**
 * On a Kids account, a link to the Kids libraries' suggested titles while
 * no title has the kids tag, so the Kids libraries show nothing yet.
 */
export function KidsSuggestLink({
  status,
  tags,
}: {
  status: KidsStatus | undefined;
  /** Owner tags in use with their title counts; undefined while loading. */
  tags: { tag: string; count: number }[] | undefined;
}) {
  const library = status?.state === "kids" ? status.kidsLibraries[0] : undefined;
  if (!library || !tags || tags.some((x) => x.tag === "kids" && x.count > 0)) return null;
  return (
    <p className="px-1 text-sm text-fg-muted">
      {t("No titles have the kids tag yet, so the Kids libraries are empty.")}{" "}
      <Link
        className="font-medium text-primary underline"
        to={`/libraries/${library.id}?${SUGGEST_PARAM}=1`}
      >
        {t("Suggest titles")}
      </Link>
    </p>
  );
}

/** Rows for the daily limit, today's watch time with bonus time, and episodes in a row. */
export function WatchTimeRows({
  viewerId,
  policy,
  watch,
  onChange,
  onWatch,
}: {
  viewerId: number;
  policy: SafetyPolicy;
  watch: WatchStatus | undefined;
  onChange: (p: Partial<SafetyPolicy>) => void;
  onWatch: (w: WatchStatus) => void;
}) {
  const [busy, setBusy] = useState(false);
  const bonus = async (minutes: number) => {
    setBusy(true);
    try {
      onWatch(await grantBonus(viewerId, minutes));
    } catch {
      // grantBonus showed the error.
    } finally {
      setBusy(false);
    }
  };
  return (
    <>
      <SettingsRow
        title={t("Daily limit on school days")}
        description={
          friSatWeekend(policy)
            ? t("Minutes, Sunday to Thursday. 0 is no limit.")
            : t("Minutes, Monday to Friday. 0 is no limit.")
        }
        control={
          <NumberInput
            className="w-28"
            aria-label={t("Daily limit on school days")}
            min={0}
            max={1440}
            value={policy.dailyMinutesSchoolDay ?? 0}
            onChange={(n) => onChange({ dailyMinutesSchoolDay: Math.max(0, Math.round(n)) })}
          />
        }
      />
      <SettingsRow
        title={t("Daily limit on weekends")}
        description={
          friSatWeekend(policy)
            ? t("Minutes, Friday and Saturday. 0 is no limit.")
            : t("Minutes, Saturday and Sunday. 0 is no limit.")
        }
        control={
          <NumberInput
            className="w-28"
            aria-label={t("Daily limit on weekends")}
            min={0}
            max={1440}
            value={policy.dailyMinutesWeekend ?? 0}
            onChange={(n) => onChange({ dailyMinutesWeekend: Math.max(0, Math.round(n)) })}
          />
        }
      />
      {watch?.limited ? (
        <SettingsRow
          title={t("Bonus time")}
          description={`${watchSummary(watch)} ${t("Bonus time ends at midnight ({zone}).", { zone: watch.timezone })}`}
          control={<BonusButtons busy={busy} onBonus={(m) => void bonus(m)} />}
        />
      ) : null}
      <SettingsRow
        title={t("Episodes in a row")}
        description={t(
          "After this many, the next title waits for a 30-minute break. A movie counts as one. 0 is no limit.",
        )}
        control={
          <NumberInput
            className="w-28"
            aria-label={t("Episodes in a row")}
            min={0}
            max={50}
            value={policy.episodesInARow ?? 0}
            onChange={(n) => onChange({ episodesInARow: Math.max(0, Math.round(n)) })}
          />
        }
      />
    </>
  );
}

/** Rows for limit warnings, the stop messages and the paused-stream stop. */
export function LimitMessageRows({
  policy,
  onChange,
}: {
  policy: SafetyPolicy;
  onChange: (p: Partial<SafetyPolicy>) => void;
}) {
  const warnings = policy.limitWarnings ?? [];
  const placeholders = { minutes: "{minutes}", time: "{time}" };
  const setWarning = (i: number, w: { minutes: number; text?: string }) =>
    onChange({ limitWarnings: warnings.map((x, j) => (j === i ? w : x)) });
  return (
    <>
      <SettingsRow
        title={t("Warn before a limit stops playback")}
        description={
          warnings.length
            ? t(
                "Use {minutes} for the minutes left and {time} for the time it stops.",
                placeholders,
              )
            : t("Warnings 10, 5 and 1 minutes before, in the default words.")
        }
        control={
          <Switch
            checked={!policy.limitWarningsOff}
            onChange={(e) => onChange({ limitWarningsOff: !e.target.checked })}
            aria-label={t("Warn before a limit stops playback")}
          />
        }
      />
      {!policy.limitWarningsOff ? (
        <SettingsRow
          stacked
          title={t("Warnings")}
          control={
            <div className="space-y-2">
              {warnings.map((w, i) => (
                <div key={i} className="flex items-center gap-2">
                  <NumberInput
                    className="w-20"
                    aria-label={t("Minutes before")}
                    min={1}
                    max={120}
                    value={w.minutes}
                    onChange={(n) =>
                      setWarning(i, { ...w, minutes: Math.min(120, Math.max(1, Math.round(n))) })
                    }
                  />
                  <Input
                    className="flex-1"
                    aria-label={t("Warning text")}
                    placeholder={t("Default text")}
                    maxLength={300}
                    value={w.text ?? ""}
                    onChange={(e) => setWarning(i, { ...w, text: e.target.value })}
                  />
                  <Button
                    variant="ghost"
                    size="icon"
                    aria-label={t("Remove")}
                    onClick={() => onChange({ limitWarnings: warnings.filter((_, j) => j !== i) })}
                  >
                    <Trash2 size={14} />
                  </Button>
                </div>
              ))}
              {warnings.length < 5 ? (
                <Button
                  variant="outline"
                  size="sm"
                  onClick={() =>
                    onChange({
                      limitWarnings: warnings.length
                        ? [...warnings, { minutes: 1 }]
                        : [{ minutes: 10 }, { minutes: 5 }, { minutes: 1 }],
                    })
                  }
                >
                  <Plus size={13} /> {warnings.length ? t("Add warning") : t("Customize warnings")}
                </Button>
              ) : null}
            </div>
          }
        />
      ) : null}
      <SettingsRow
        title={t("Bedtime stop message")}
        description={t("Shown when bedtime stops playback. Leave empty for the default text.")}
        control={
          <Input
            className="w-72"
            aria-label={t("Bedtime stop message")}
            maxLength={300}
            value={policy.bedtimeStopMessage ?? ""}
            onChange={(e) => onChange({ bedtimeStopMessage: e.target.value })}
          />
        }
      />
      <SettingsRow
        title={t("Watch time stop message")}
        description={t(
          "Shown when today's watch time stops playback. Leave empty for the default text.",
        )}
        control={
          <Input
            className="w-72"
            aria-label={t("Watch time stop message")}
            maxLength={300}
            value={policy.limitStopMessage ?? ""}
            onChange={(e) => onChange({ limitStopMessage: e.target.value })}
          />
        }
      />
      <SettingsRow
        title={t("Stop paused streams")}
        description={t("Minutes a stream can stay paused before it stops. 0 is off.")}
        control={
          <NumberInput
            className="w-28"
            aria-label={t("Stop paused streams")}
            min={0}
            max={1440}
            value={policy.pausedStopMinutes ?? 0}
            onChange={(n) => onChange({ pausedStopMinutes: Math.max(0, Math.round(n)) })}
          />
        }
      />
    </>
  );
}

/**
 * The bedtime switch and, when it is on, the school-night and weekend-night
 * times, wake time, days and the stop at bedtime. between renders after the
 * switch (the owner's page lists old allowed hours there).
 */
export function BedtimeRows({
  policy,
  onChange,
  between,
}: {
  policy: SafetyPolicy;
  onChange: (p: Partial<SafetyPolicy>) => void;
  between?: ReactNode;
}) {
  const p = policy;
  return (
    <>
      <SettingsRow
        title={t("Bedtime")}
        control={
          <Switch
            checked={!!p.bedtime}
            onChange={(e) =>
              onChange({
                allowedHours: [],
                bedtime: e.target.checked
                  ? { time: "20:00", wakeTime: "06:00", timezone: p.timezone }
                  : null,
              })
            }
            aria-label={t("Bedtime")}
          />
        }
      />
      {between}
      {p.bedtime ? (
        <>
          <SettingsRow
            title={t("Bedtime on school nights")}
            description={bedtimeNights(p).school}
            control={
              <input
                type="time"
                className="rounded border border-border bg-background px-3 py-2"
                aria-label={t("Bedtime on school nights")}
                required
                value={p.bedtime.time}
                onChange={(e) => onChange({ bedtime: { ...p.bedtime!, time: e.target.value } })}
              />
            }
          />
          <SettingsRow
            title={t("Bedtime on weekend nights")}
            description={bedtimeNights(p).weekend}
            control={
              <input
                type="time"
                className="rounded border border-border bg-background px-3 py-2"
                aria-label={t("Bedtime on weekend nights")}
                value={p.bedtime.weekendTime ?? ""}
                onChange={(e) =>
                  onChange({
                    bedtime: { ...p.bedtime!, weekendTime: e.target.value || undefined },
                  })
                }
              />
            }
          />
          <SettingsRow
            title={t("Wake time")}
            control={
              <input
                type="time"
                className="rounded border border-border bg-background px-3 py-2"
                aria-label={t("Wake time")}
                required
                value={p.bedtime.wakeTime || "06:00"}
                onChange={(e) => onChange({ bedtime: { ...p.bedtime!, wakeTime: e.target.value } })}
              />
            }
          />
          <SettingsRow
            title={t("Days")}
            description={t(
              "Choose the days bedtime starts. With no days selected, it applies every day.",
            )}
            control={
              <ChipGroup
                ariaLabel={t("Days")}
                options={[
                  { value: 0, label: t("Sunday") },
                  { value: 1, label: t("Monday") },
                  { value: 2, label: t("Tuesday") },
                  { value: 3, label: t("Wednesday") },
                  { value: 4, label: t("Thursday") },
                  { value: 5, label: t("Friday") },
                  { value: 6, label: t("Saturday") },
                ]}
                value={p.bedtime.days ?? []}
                onChange={(days) => onChange({ bedtime: { ...p.bedtime!, days } })}
              />
            }
          />
          <SettingsRow
            title={t("Stop playback at bedtime")}
            description={t("When off, what is playing at bedtime can finish.")}
            control={
              <Switch
                checked={!!p.stopAtBedtime}
                onChange={(e) => onChange({ stopAtBedtime: e.target.checked })}
                aria-label={t("Stop playback at bedtime")}
              />
            }
          />
        </>
      ) : null}
    </>
  );
}

/** A viewer the parent picker can list. */
type ParentCandidate = { id: number; title?: string; username?: string; isOwner?: boolean };

/**
 * The owner's parent picker on a Kids account: viewers who may change the
 * kid's watch time, bedtime and messages from their own account page. Not
 * the owner, the kid, or another Kids account. While the Kids account is
 * off it only lists the parents kept, who have no access then.
 */
export function ParentsRow({
  viewerId,
  status,
  parents,
  viewers,
  kids,
  onChanged,
}: {
  viewerId: number;
  status: KidsStatus | undefined;
  parents: ViewerRef[];
  viewers: ParentCandidate[] | undefined;
  /** Viewer ids that are Kids accounts. */
  kids: Set<number>;
  onChanged: (next: ViewerSafety) => void;
}) {
  const [busy, setBusy] = useState(false);
  const on = status?.state === "kids";
  if (!status || (!on && parents.length === 0)) return null;
  const linked = new Set(parents.map((p) => p.id));
  // Parents are added one at a time: there is no "select all", so one click
  // never hands every viewer a kid's limits.
  const candidates = (viewers ?? [])
    .filter((v) => on && !linked.has(v.id) && !v.isOwner && v.id !== viewerId && !kids.has(v.id))
    .map((v) => ({
      value: String(v.id),
      label: v.title || v.username || String(v.id),
      hint: v.title && v.username && v.title !== v.username ? v.username : undefined,
    }));
  const ids = parents.map((p) => String(p.id));
  const save = async (next: string[]) => {
    setBusy(true);
    try {
      onChanged(
        await apiFetch<ViewerSafety>(`/safety/viewers/${viewerId}/parents`, {
          method: "PUT",
          body: JSON.stringify({ parents: next.map(Number) }),
        }),
      );
      toast.success(t("Parents saved"));
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <SettingsRow
      title={t("Parents")}
      description={
        on
          ? t(
              "Parents can change this kid's watch time, bedtime and messages from their own account page. Libraries and the Kids switch stay with you.",
            )
          : t("Parents have no access while the Kids account is off.")
      }
      control={
        <div className="flex w-full min-w-0 flex-col gap-2 sm:w-72">
          {parents.length ? (
            <ul aria-label={t("Parents")} className="flex flex-wrap gap-1.5">
              {parents.map((p) => (
                <li key={p.id}>
                  <Badge variant="secondary" className="gap-1 pr-1">
                    {p.name}
                    <button
                      type="button"
                      className="rounded-sm p-0.5 hover:bg-black/10 disabled:opacity-50"
                      aria-label={t("Remove {name} as a parent", { name: p.name })}
                      disabled={busy}
                      onClick={() => void save(ids.filter((id) => id !== String(p.id)))}
                    >
                      <X size={12} />
                    </button>
                  </Badge>
                </li>
              ))}
            </ul>
          ) : null}
          {on ? (
            <SearchSelect
              {...searchSelectLabels()}
              ariaLabel={t("Add a parent")}
              placeholder={t("Add a parent…")}
              value=""
              onChange={(id) => {
                if (id) void save([...ids, id]);
              }}
              options={candidates}
              disabled={busy || candidates.length === 0}
            />
          ) : null}
        </div>
      }
    />
  );
}

/** "Parent of": the kids a viewer is linked to as a parent. */
export function ParentOfRow({ kids }: { kids: ViewerRef[] }) {
  if (kids.length === 0) return null;
  return (
    <SettingsRow
      title={t("Parent of")}
      description={t(
        "This viewer can change these kids' watch time, bedtime and messages from their own account page.",
      )}
      control={
        <span className="text-sm" data-parent-of="">
          {kids.map((k) => k.name).join(", ")}
        </span>
      }
    />
  );
}

/** Compose a message for one stream or all of a viewer's streams. */
export function PlayerMessageDialog({
  open,
  title,
  plex,
  onClose,
  onSend,
}: {
  open: boolean;
  title: string;
  /** True when a target is a Plex app, which cannot show messages. */
  plex: boolean;
  onClose: () => void;
  onSend: (message: string, stop: boolean) => Promise<boolean>;
}) {
  const id = useId();
  const [text, setText] = useState("");
  const [busy, setBusy] = useState(false);
  const message = text.trim();
  const send = async (stop: boolean) => {
    setBusy(true);
    try {
      if (await onSend(message, stop)) {
        setText("");
        onClose();
      }
    } finally {
      setBusy(false);
    }
  };
  return (
    <Dialog
      open={open}
      onClose={onClose}
      size="sm"
      title={title}
      footer={
        <>
          <Button variant="outline" disabled={busy} onClick={onClose}>
            {t("Cancel")}
          </Button>
          <Button variant="outline" disabled={busy || !message} onClick={() => void send(true)}>
            {t("Stop with this message")}
          </Button>
          <Button disabled={busy || !message} onClick={() => void send(false)}>
            {t("Send")}
          </Button>
        </>
      }
    >
      <div className="space-y-2">
        <label htmlFor={id} className="text-xs font-medium text-fg">
          {t("Message")}
        </label>
        <Textarea
          id={id}
          rows={4}
          maxLength={MAX_PLAYER_MESSAGE}
          value={text}
          onChange={(e) => setText(e.target.value)}
          autoFocus
        />
        {plex ? (
          <p className="text-xs text-fg-muted">
            {t(
              "Plex apps can't show messages. Stop with this message to show it there as the reason.",
            )}
          </p>
        ) : null}
      </div>
    </Dialog>
  );
}

/** Toast where a message went; false when nothing was playing. */
export function reportMessage(r: MessageResult, stop: boolean): boolean {
  if (!r.streams) {
    toast.error(t("Nothing is playing"));
    return false;
  }
  if (stop) toast.success(r.stopped === 1 ? t("Stream stopped") : t("Streams stopped"));
  else if (r.plex && !r.shown) toast.warning(t("Plex apps can't show messages."));
  else toast.success(t("Message sent"));
  return true;
}

async function grantBonus(viewerId: number, minutes: number): Promise<WatchStatus> {
  try {
    const next = await apiFetch<WatchStatus>(`/safety/viewers/${viewerId}/bonus`, {
      method: "POST",
      body: JSON.stringify({ minutes }),
    });
    toast.success(t("Added {time} for today", { time: formatMinutes(minutes) }));
    return next;
  } catch (e) {
    toast.error(errorMessage(e));
    throw e;
  }
}

/** Today's watch time in one sentence. */
export function watchSummary(watch: WatchStatus): string {
  const used = Math.floor(watch.usedSeconds / 60);
  const left = Math.ceil(watch.leftSeconds / 60);
  const text = watch.limited
    ? watch.exhausted
      ? t("{used} watched. Today's watch time is used up.", { used: formatMinutes(used) })
      : t("{used} watched, {left} left.", {
          used: used ? formatMinutes(used) : unit(0, "minute"),
          left: formatMinutes(left),
        })
    : t("{used} watched. No daily limit today.", {
        used: used ? formatMinutes(used) : unit(0, "minute"),
      });
  return watch.bonusMinutes
    ? `${text} ${t("Includes {time} of bonus time.", { time: formatMinutes(watch.bonusMinutes) })}`
    : text;
}

/** The +15 min, +30 min and +1 h bonus time buttons. */
export function BonusButtons({
  busy,
  onBonus,
}: {
  busy: boolean;
  onBonus: (minutes: number) => void;
}) {
  return (
    <div className="flex flex-wrap gap-2">
      {[15, 30, 60].map((m) => (
        <Button
          key={m}
          size="sm"
          variant="outline"
          disabled={busy}
          aria-label={t("Add {time} for today", { time: formatMinutes(m) })}
          onClick={() => onBonus(m)}
        >
          +{formatMinutes(m)}
        </Button>
      ))}
    </div>
  );
}

/** Overview card: today's watch time, bonus time and a message to the viewer. */
export function WatchToday({ viewerId, name }: { viewerId: number; name: string }) {
  const state = useAsync(
    (signal) => apiFetch<ViewerSafety>(`/safety/viewers/${viewerId}`, { signal }),
    [viewerId],
  );
  const [busy, setBusy] = useState(false);
  const [messaging, setMessaging] = useState(false);
  const watch = state.data?.watch;
  if (!watch) return null;
  const bonus = async (minutes: number) => {
    setBusy(true);
    try {
      const next = await grantBonus(viewerId, minutes);
      state.setData((d) => ({ ...d!, watch: next }));
    } catch {
      // grantBonus showed the error.
    } finally {
      setBusy(false);
    }
  };
  const message = async (text: string, stop: boolean) => {
    try {
      const r = await apiFetch<MessageResult>(`/safety/viewers/${viewerId}/message`, {
        method: "POST",
        body: JSON.stringify({ message: text, stop }),
      });
      return reportMessage(r, stop);
    } catch (e) {
      toast.error(errorMessage(e));
      return false;
    }
  };
  return (
    <DashboardPanel title={t("Watch time today")} icon={<Hourglass size={16} />}>
      <div className="space-y-3 text-sm">
        <p>{watchSummary(watch)}</p>
        {watch.episodesInARow ? (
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
        <div className="flex flex-wrap gap-2">
          {watch.limited ? <BonusButtons busy={busy} onBonus={(m) => void bonus(m)} /> : null}
          <Button size="sm" variant="outline" onClick={() => setMessaging(true)}>
            <MessageSquare size={13} /> {t("Message this viewer's streams")}
          </Button>
        </div>
        {watch.limited ? (
          <p className="text-xs text-fg-muted">
            {t("Bonus time ends at midnight ({zone}).", { zone: watch.timezone })}
          </p>
        ) : null}
      </div>
      <PlayerMessageDialog
        open={messaging}
        title={t("Message {name}'s streams", { name })}
        plex
        onClose={() => setMessaging(false)}
        onSend={message}
      />
    </DashboardPanel>
  );
}
