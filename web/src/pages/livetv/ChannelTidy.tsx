import { SourceOrder } from "./SourceOrder";
import { Button, Checkbox, Select, toast } from "@braedonsaunders/appkit-ui";
import { useEffect, useMemo, useState } from "react";
import { t, tn } from "../../i18n";
import { formatDateTime, formatNumber } from "../../lib/format";
import type { Channel, ChannelSummary } from "./model";
import {
  editRule,
  groupKey,
  limit,
  tidy,
  type Page,
  type Request,
  type Rule,
  type TidyGroup,
} from "./tidy";

export function useGroupPolicies(channels: ChannelSummary[] | null) {
  const [rule, setRule] = useState<Rule>();
  const [failed, setFailed] = useState(false);
  const [retry, setRetry] = useState(0);
  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    tidy
      .rule(signal)
      .then((r) => {
        if (!signal.aborted) {
          setRule(r);
          setFailed(false);
        }
      })
      .catch(() => {
        if (!signal.aborted) setFailed(true);
      });
    return () => controller.abort();
  }, [channels, retry]);
  const active = useMemo(() => new Set(rule?.groups?.map(groupKey)), [rule]);
  const scheduled = useMemo(() => new Set(rule?.schedule?.map(groupKey)), [rule]);
  return { rule, scheduled, active, failed, reload: () => setRetry((n) => n + 1) };
}

export type GroupControls = {
  rules: ReturnType<typeof useGroupPolicies>;
  review: (request: Request) => void;
};

export function GroupState({ rules, group }: { rules: GroupControls["rules"]; group: TidyGroup }) {
  return (
    <>
      {" "}
      {rules.active.has(groupKey(group)) ? (
        <span className="block text-xs text-primary">{t("Clean up on")}</span>
      ) : null}{" "}
      {rules.scheduled.has(groupKey(group)) && (
        <span className="block text-xs text-primary">{t("Event schedule on")}</span>
      )}{" "}
    </>
  );
}

export function GroupActions({
  rules,
  review,
  groups,
  disabled,
}: GroupControls & {
  groups: TidyGroup[] | null;
  disabled: boolean;
}) {
  if (rules.failed) return <Button onClick={rules.reload}>{t("Try again")}</Button>;
  const canStop = groups
    ? groups.some((g) => rules.scheduled.has(groupKey(g)))
    : rules.scheduled.size > 0;
  const canRestore = groups
    ? groups.some((g) => rules.active.has(groupKey(g)))
    : rules.active.size || Object.keys(rules.rule?.keep ?? {}).length;
  return (
    <>
      {[false, true].map((restore) =>
        restore && !canRestore ? null : (
          <Button
            key={String(restore)}
            size="sm"
            variant="outline"
            disabled={disabled || !rules.rule || groups?.length === 0}
            onClick={() => review({ groups: groups ?? undefined, restore })}
          >
            {restore ? t("Restore") : t("Clean up")}
          </Button>
        ),
      )}
      {[false, true].map((restore) =>
        restore && !canStop ? null : (
          <Button
            key={"events" + restore}
            size="sm"
            variant="outline"
            disabled={disabled || !rules.rule || groups?.length === 0}
            onClick={() => review({ events: true, groups: groups ?? undefined, restore })}
          >
            {restore ? t("Turn off schedule") : t("Event schedule")}
          </Button>
        ),
      )}
      {groups?.length === 1 && <SourceOrder group={groups[0]!} disabled={disabled} />}
    </>
  );
}

const leadHours = [1, 2, 3, 4, 6, 8, 12, 24];
const stayHours = [0.25, 0.5, 1, 2, 3, 4, 6, 12];

const hoursLabel = (hours: number) =>
  hours < 1
    ? tn(hours * 60, "{count} minute", "{count} minutes")
    : tn(hours, "{count} hour", "{count} hours");

/** When game channels are listed. One setting for the server's event channels. */
function EventTimes({
  rule,
  disabled,
  onChange,
}: {
  rule: Rule;
  disabled: boolean;
  onChange: (rule: Rule) => void;
}) {
  return (
    <fieldset className="flex flex-wrap gap-x-6 gap-y-2 border-b border-border p-3">
      <legend className="sr-only">{t("All event channels")}</legend>
      {(
        [
          ["eventLead", t("Show before the start"), leadHours],
          ["eventStay", t("Keep after the end"), stayHours],
        ] as const
      ).map(([field, label, hours]) => (
        <label key={field} className="flex items-center gap-2">
          <span>{label}</span>
          <Select
            value={rule[field] || 60}
            disabled={disabled}
            onChange={(e) => onChange({ ...rule, [field]: Number(e.currentTarget.value) })}
          >
            {hours.map((h) => (
              <option key={h} value={h * 60}>
                {hoursLabel(h)}
              </option>
            ))}
          </Select>
        </label>
      ))}
      <span className="self-center text-xs text-fg-muted">{t("All event channels")}</span>
    </fieldset>
  );
}

type PreviewProps = { onCancel: () => void; onSaved: () => void; disabled?: boolean };
export function TidyPreview({
  request,
  onCancel,
  onSaved,
  disabled,
}: PreviewProps & { request: Request }) {
  const [draft, setDraft] = useState<Rule>();
  const [offset, setOffset] = useState(0);
  const [originals, setOriginals] = useState(false);
  const [page, setPage] = useState<Page>();
  const [error, setError] = useState("");
  const [saving, setSaving] = useState(false);
  const [retry, setRetry] = useState(0);
  const selectable = !request.events && !request.channel && !request.restore;
  function fail(e: unknown) {
    setError(
      (e as { status?: number })?.status === 409
        ? t("Channels changed. Refresh the preview.")
        : t("Couldn't update the channels"),
    );
  }
  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    setPage(undefined);
    if (!draft) {
      tidy
        .rule(signal, !request.restore && !request.channel && !request.groups, request.events)
        .then((rule) => {
          if (!signal.aborted) setDraft(editRule(rule, request));
        })
        .catch((e) => {
          if (!signal.aborted) fail(e);
        });
    } else {
      tidy
        .preview(draft, offset, originals, signal)
        .then((p) => {
          if (signal.aborted) return;
          if (offset && offset >= p.total) setOffset(Math.max(0, offset - limit));
          else setPage(p);
        })
        .catch((e) => {
          if (!signal.aborted) fail(e);
        });
    }
    return () => controller.abort();
  }, [request, draft, offset, originals, selectable, retry]);
  useEffect(() => {
    function escape(e: KeyboardEvent) {
      if (e.key === "Escape" && !saving && !request.channel) onCancel();
    }
    window.addEventListener("keydown", escape);
    return () => window.removeEventListener("keydown", escape);
  }, [onCancel, request.channel, saving]);
  async function apply() {
    if (!draft || saving || !page || disabled) return;
    setSaving(true);
    try {
      const result = await tidy.apply(draft);
      toast.success(t("Channels updated"), {
        description: t("Updated") + " · " + formatNumber(result.changed),
      });
      onSaved();
    } catch (e) {
      fail(e);
      setSaving(false);
    }
  }
  const times = request.events && !request.restore;
  return (
    <section
      aria-label={t("Channel preview")}
      className="flex min-h-0 min-w-0 flex-1 flex-col text-sm"
    >
      {times && draft && !error && (
        <EventTimes rule={draft} disabled={saving} onChange={setDraft} />
      )}
      <div
        key={offset + String(originals)}
        className="app-scroll min-h-0 flex-1 divide-y divide-border overflow-y-auto"
      >
        {error ? (
          <p role="alert">{error}</p>
        ) : !draft || !page ? (
          <p role="status">{t("Loading preview…")}</p>
        ) : !page.rows?.length && !times ? (
          <p className="p-3">{t("No changes")}</p>
        ) : (
          page.rows?.map((row) => (
            <label
              key={row.id}
              className="flex items-center gap-2 px-3 py-3 hover:bg-surface-hover"
            >
              {selectable && (
                <Checkbox
                  checked={!draft.keep?.[row.id]}
                  disabled={saving}
                  onChange={() =>
                    setDraft(editRule(draft, { channel: row.id, restore: !draft.keep?.[row.id] }))
                  }
                />
              )}
              <span className="text-xs tabular-nums text-fg-muted">{row.number}</span>
              <span className="grid min-w-0 flex-1 gap-1 text-start [overflow-wrap:anywhere] lg:grid-cols-2">
                <span className="text-fg-muted">{row.name}</span>
                <span>
                  {row.hidden
                    ? t("Hidden")
                    : row.backupFor
                      ? t("Backup for {number}", { number: row.backupFor })
                      : row.nextName}
                  {row.startsAt && (
                    <span className="block text-xs text-fg-muted">
                      {formatDateTime(new Date(row.startsAt).toISOString())}
                    </span>
                  )}
                </span>
              </span>
            </label>
          ))
        )}
      </div>
      <div className="sticky bottom-0 flex flex-wrap items-center gap-2 rounded-xl border border-border bg-surface p-3">
        {page && !error && (
          <>
            <strong>
              {request.events
                ? request.restore
                  ? t("Turn off schedule")
                  : t("Event schedule")
                : request.restore
                  ? t("Restore")
                  : t("Clean up")}{" "}
              · {formatNumber(page.changed)}
            </strong>
            {selectable && (originals || Object.keys(draft?.keep ?? {}).length > 0) && (
              <Button
                size="sm"
                disabled={saving}
                onClick={() => {
                  setOriginals(!originals);
                  setOffset(0);
                }}
              >
                {originals ? t("Channel preview") : t("Original")}
              </Button>
            )}
            {page.total > limit && (
              <>
                <Button
                  size="sm"
                  disabled={saving || !offset}
                  onClick={() => setOffset(offset - limit)}
                >
                  {t("Previous")}
                </Button>
                <span>
                  {offset + 1}–{Math.min(offset + limit, page.total)} / {page.total}
                </span>
                <Button
                  size="sm"
                  disabled={saving || offset + limit >= page.total}
                  onClick={() => setOffset(offset + limit)}
                >
                  {t("Next")}
                </Button>
              </>
            )}
          </>
        )}
        <Button className="ms-auto" variant="ghost" size="sm" disabled={saving} onClick={onCancel}>
          {t("Cancel")}
        </Button>
        {error ? (
          <Button
            size="sm"
            onClick={() => {
              setError("");
              setDraft(undefined);
              setOriginals(false);
              setOffset(0);
              setRetry(retry + 1);
            }}
          >
            {t("Refresh preview")}
          </Button>
        ) : (
          <Button size="sm" disabled={!page || disabled || saving} onClick={() => void apply()}>
            {t("Apply")}
          </Button>
        )}
      </div>
    </section>
  );
}

export function ChannelExceptions({
  channel,
  dirty,
  onSaved,
}: {
  channel: Channel;
  dirty?: boolean;
  onSaved: () => void;
}) {
  const [request, setRequest] = useState<Request>();
  const state = channel.tidy;
  if (request)
    return (
      <TidyPreview
        request={request}
        disabled={dirty}
        onCancel={() => setRequest(undefined)}
        onSaved={() => {
          setRequest(undefined);
          onSaved();
        }}
      />
    );
  if (state?.event) return <span>{t("Event schedule on")}</span>;
  if (!state?.keepOriginal && !state?.heading && !state?.cleanName) return null;
  return (
    <div className="text-xs text-fg-muted [overflow-wrap:anywhere]">
      {channel.providerName && (
        <span>
          {t("Original")} · {channel.providerName}
        </span>
      )}
      <Button
        size="sm"
        variant="ghost"
        className="max-sm:flex max-sm:-ms-3"
        disabled={dirty}
        onClick={() => setRequest({ channel: channel.id, restore: !state.keepOriginal })}
      >
        {state.keepOriginal ? t("Clean up") : t("Restore")}
      </Button>
    </div>
  );
}
