import { Badge, Button, Spinner, confirmDialog, toast } from "@braedonsaunders/appkit-ui";
import { CalendarClock, Circle, HardDrive, Shield } from "lucide-react";
import { useState, type ReactNode } from "react";
import { useSearchParams } from "react-router-dom";
import { SubtabNav } from "../../components/layout";
import { ErrorPanel } from "../../components/feedback";
import { t, tn } from "../../i18n";
import { errorMessage } from "../../lib/api";
import { formatBytes } from "../../lib/format";
import { useAsync, useInterval, type AsyncState } from "../../lib/hooks";
import { dayClock, type ChannelSummary } from "./model";
import { dvr, recordingLabel, type Airing, type DVRStatus, type Recording, type Rule } from "./dvr";
import { DVRRuleDrawer } from "./DVRRuleDrawer";

function kindLabel(kind: Rule["kind"]) {
  switch (kind) {
    case "series":
      return t("Series");
    case "movie":
      return t("Movie");
    case "keyword":
      return t("Keyword");
  }
}

function Empty({ children }: { children: ReactNode }) {
  return <p className="px-4 py-5 text-sm text-fg-muted">{children}</p>;
}

function Row({ title, detail, actions }: { title: string; detail: ReactNode; actions: ReactNode }) {
  return (
    <li className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2 px-4 py-3">
      <div className="min-w-0 flex-1 basis-32">
        <p className="text-sm font-medium break-words">{title}</p>
        <div className="mt-1 flex flex-wrap items-center gap-x-2 gap-y-1 text-xs text-fg-muted">
          {detail}
        </div>
      </div>
      <div className="flex flex-wrap items-center gap-2">{actions}</div>
    </li>
  );
}

function name(p: Airing) {
  return p.showTitle || p.title;
}

export function DVRRecordings({
  channels,
  openSettings,
  status,
  search,
  editing,
  onEdit,
}: {
  channels: ChannelSummary[];
  openSettings: () => void;
  status: AsyncState<DVRStatus | undefined>;
  search: string;
  editing: Rule | undefined;
  onEdit: (rule?: Rule) => void;
}) {
  if (status.error)
    return (
      <div className="p-4">
        <ErrorPanel error={status.error} onRetry={() => void status.reload()} />
      </div>
    );
  if (!status.data)
    return (
      <div className="p-4">
        <Spinner label={t("Loading recordings")} />
      </div>
    );
  if (!status.data.available)
    return (
      <div className="space-y-3 p-4">
        <p className="text-sm text-fg-muted">{t("Recording is unavailable.")}</p>
        <Button onClick={openSettings}>{t("Live TV settings")}</Button>
      </div>
    );
  return (
    <RecordingLists
      status={status.data}
      channels={channels}
      search={search}
      editing={editing}
      onEdit={onEdit}
    />
  );
}

function RecordingLists({
  status,
  channels,
  search,
  editing,
  onEdit,
}: {
  status: DVRStatus;
  channels: ChannelSummary[];
  search: string;
  editing: Rule | undefined;
  onEdit: (rule?: Rule) => void;
}) {
  const [params, setParams] = useSearchParams();
  const selected = params.get("tab");
  const tab = selected === "rules" || selected === "recorded" ? selected : "upcoming";
  const query = search.trim().toLocaleLowerCase();
  const searchRecordings = tab === "recorded" && !!query;
  const matches = (...fields: (string | undefined)[]) =>
    !query || fields.some((field) => field?.toLocaleLowerCase().includes(query));
  const channelName = (id?: string) => channels.find((channel) => channel.id === id)?.name;
  const matchesProgramme = (p: Airing) =>
    matches(p.title, p.showTitle, p.episodeTitle, p.channelName || channelName(p.channelId));
  const tabs = [
    { key: "upcoming", label: t("Upcoming") },
    { key: "rules", label: t("Recording rules") },
    { key: "recorded", label: t("Recorded") },
  ];
  const jobs = useAsync(dvr.jobs, []);
  const storage = useAsync(dvr.storage, []);
  const rules = useAsync(dvr.rules, []);
  const [cursor, setCursor] = useState("");
  const [previous, setPrevious] = useState<string[]>([]);
  const recordingCursor = searchRecordings ? "" : cursor;
  const recordings = useAsync(
    async (signal) => ({
      cursor: recordingCursor,
      searching: searchRecordings,
      page: searchRecordings
        ? { items: await dvr.recordingInventory(signal), next: undefined }
        : await dvr.recordings(recordingCursor, signal),
    }),
    [recordingCursor, searchRecordings],
  );
  const [busy, setBusy] = useState(false);

  useInterval(() => {
    void jobs.reload();
    void storage.reload();
    if (!busy) void recordings.reload();
  }, 30_000);

  async function mutate(
    title: string | undefined,
    action: () => Promise<void>,
    message?: string,
    confirmLabel = t("Confirm"),
  ) {
    if (
      title &&
      !(await confirmDialog({
        title,
        message: message ?? "",
        confirmLabel,
        tone: "danger",
      }))
    )
      return;
    setBusy(true);
    try {
      await action();
    } catch (e) {
      toast.error(t("Couldn't update recordings"), { description: errorMessage(e) });
    } finally {
      setBusy(false);
    }
  }

  const active = jobs.data?.filter((job) => job.status === "recording") ?? [];
  const activeCount = jobs.data ? active.length : status.active;
  const pending = jobs.data?.filter((job) => job.status !== "recording") ?? [];
  const next = pending.find((job) => job.status === "scheduled");
  const space = storage.data;
  const page =
    recordings.data?.cursor === recordingCursor && recordings.data.searching === searchRecordings
      ? recordings.data.page
      : undefined;
  const upcoming = [...active, ...pending].filter((job) => matchesProgramme(job.programme));
  const matchingRules = (rules.data ?? []).filter((rule) =>
    matches(rule.title, rule.keyword, channelName(rule.channelId)),
  );
  const recorded = (page?.items ?? []).filter((rec) => matchesProgramme(rec.programme));
  const error =
    storage.error || { upcoming: jobs.error, rules: rules.error, recorded: recordings.error }[tab];
  function deleteRecording(recording: Recording) {
    if (recording.protect) return;
    void mutate(
      t("Delete {name}?", { name: name(recording.programme) }),
      async () => {
        await dvr.deleteRecording(recording.id);
        void storage.reload();
        if (!searchRecordings && page?.items?.length === 1 && previous.length) {
          setCursor(previous.at(-1)!);
          setPrevious(previous.slice(0, -1));
        } else {
          await recordings.reload();
        }
      },
      t("This deletes the recording file."),
      t("Delete"),
    );
  }

  return (
    <div className="mx-auto w-full max-w-[90rem] space-y-4 p-4 sm:p-6">
      <div className="min-w-0 [&>div]:mb-0">
        <SubtabNav
          ariaLabel={t("Recordings")}
          tabs={tabs}
          active={tab}
          onSelect={(key) => {
            if (key === tab) return;
            onEdit();
            setParams((current) => {
              const next = new URLSearchParams(current);
              if (key === "upcoming") next.delete("tab");
              else next.set("tab", key);
              return next;
            });
          }}
          className="flex-wrap"
        />
      </div>
      <div className="flex flex-wrap gap-x-6 gap-y-2 rounded-xl border border-border bg-surface px-4 py-3 text-sm">
        <span className="inline-flex min-w-0 items-center gap-2">
          <Circle
            size={12}
            className={activeCount ? "shrink-0 fill-danger text-danger" : "shrink-0 text-fg-muted"}
            aria-hidden
          />
          {activeCount
            ? tn(activeCount, "Recording {count} programme", "Recording {count} programmes")
            : t("Not recording")}
        </span>
        <span className="inline-flex min-w-0 items-center gap-2">
          <CalendarClock size={15} className="shrink-0 text-fg-muted" aria-hidden />
          {next
            ? t("Next up: {name} · {time}", {
                name: name(next.programme),
                time: dayClock(next.programme.start),
              })
            : t("Nothing scheduled next")}
        </span>
        {space && (
          <span className="inline-flex min-w-0 items-center gap-2">
            <HardDrive size={15} className="shrink-0 text-fg-muted" aria-hidden />
            {space.freeKnown
              ? t("{used} used · {free} free", {
                  used: formatBytes(space.usedBytes),
                  free: formatBytes(space.freeBytes),
                })
              : t("{used} used", { used: formatBytes(space.usedBytes) })}
          </span>
        )}
      </div>
      {error ? (
        <ErrorPanel
          error={error}
          onRetry={() =>
            void Promise.all([jobs.reload(), storage.reload(), rules.reload(), recordings.reload()])
          }
        />
      ) : null}
      <section
        aria-label={tabs.find(({ key }) => key === tab)?.label}
        className="min-w-0 overflow-hidden rounded-xl border border-border bg-surface"
      >
        {tab === "upcoming" && (
          <>
            {!jobs.data && jobs.loading ? (
              <Empty>{t("Loading…")}</Empty>
            ) : !upcoming.length && !jobs.error ? (
              <Empty>{query ? t("No matches found") : t("No upcoming recordings.")}</Empty>
            ) : null}
            <ul className="divide-y divide-border">
              {upcoming.map((job) => {
                const recording = job.status === "recording";
                const p = job.programme;
                const label = recording ? t("Stop recording") : t("Cancel recording");
                return (
                  <Row
                    key={job.id}
                    title={name(p)}
                    detail={
                      <>
                        <span>
                          {dayClock(p.start)}
                          {p.channelName ? ` · ${p.channelName}` : ""}
                        </span>
                        <Badge
                          variant={
                            recording
                              ? "destructive"
                              : job.status === "conflict"
                                ? "warning"
                                : "secondary"
                          }
                        >
                          {recordingLabel(job.status)}
                        </Badge>
                      </>
                    }
                    actions={
                      <Button
                        size="sm"
                        variant="outline"
                        disabled={busy}
                        onClick={() =>
                          void mutate(
                            recording ? t("Stop this recording?") : t("Cancel this recording?"),
                            async () => {
                              await dvr.cancel(job.id);
                              await jobs.reload();
                              void storage.reload();
                              void recordings.reload();
                            },
                          )
                        }
                      >
                        {label}
                      </Button>
                    }
                  />
                );
              })}
            </ul>
          </>
        )}
        {tab === "rules" && (
          <>
            {!matchingRules.length && !rules.error && (
              <Empty>
                {rules.loading
                  ? t("Loading…")
                  : query
                    ? t("No matches found")
                    : t("No recording rules yet.")}
              </Empty>
            )}
            <ul className="divide-y divide-border">
              {matchingRules.map((rule) => (
                <Row
                  key={rule.id}
                  title={rule.title || rule.keyword || t("Untitled")}
                  detail={
                    <>
                      <span>{kindLabel(rule.kind)}</span>
                      {!rule.enabled && <Badge variant="secondary">{t("Paused")}</Badge>}
                    </>
                  }
                  actions={
                    <>
                      <Button size="sm" variant="outline" onClick={() => onEdit(rule)}>
                        {t("Edit")}
                      </Button>
                      <Button
                        size="sm"
                        variant="ghost"
                        disabled={busy}
                        onClick={() =>
                          void mutate(
                            t("Delete this recording rule?"),
                            async () => {
                              await dvr.deleteRule(rule.id!);
                              await Promise.all([rules.reload(), jobs.reload()]);
                            },
                            undefined,
                            t("Delete"),
                          )
                        }
                      >
                        {t("Delete")}
                      </Button>
                    </>
                  }
                />
              ))}
            </ul>
          </>
        )}
        {tab === "recorded" && (
          <>
            {!recorded.length && !recordings.error && (
              <Empty>
                {recordings.loading
                  ? t("Loading…")
                  : query
                    ? t("No matches found")
                    : t("No recordings yet.")}
              </Empty>
            )}
            <ul className="divide-y divide-border">
              {recorded.map((rec) => {
                const p = rec.programme;
                const channel = p.channelName || channelName(p.channelId);
                const episode =
                  p.season && p.episode
                    ? t("S{season} E{episode}", { season: p.season, episode: p.episode })
                    : "";
                return (
                  <Row
                    key={rec.id}
                    title={name(p)}
                    detail={
                      <>
                        {episode && <span>{episode}</span>}
                        {(p.episodeTitle || (p.showTitle && p.title !== p.showTitle)) && (
                          <span className="break-words">{p.episodeTitle || p.title}</span>
                        )}
                        <span>{dayClock(p.start)}</span>
                        {channel && <span>{channel}</span>}
                        <span>{formatBytes(rec.sizeBytes)}</span>
                        {rec.status === "partial" && (
                          <Badge variant="warning">{t("Partial recording")}</Badge>
                        )}
                        {rec.status === "recording" && (
                          <Badge variant="destructive">{t("Recording")}</Badge>
                        )}
                      </>
                    }
                    actions={
                      <>
                        <Button
                          size="sm"
                          variant={rec.protect ? "secondary" : "outline"}
                          aria-pressed={Boolean(rec.protect)}
                          disabled={busy || recordings.loading}
                          onClick={() =>
                            void mutate(undefined, async () => {
                              const updated = await dvr.protect(rec.id, !rec.protect);
                              recordings.setData((current) => {
                                const result = current ?? recordings.data!;
                                return {
                                  ...result,
                                  page: {
                                    ...result.page,
                                    items:
                                      result.page.items?.map((item) =>
                                        item.id === updated.id ? updated : item,
                                      ) ?? [],
                                  },
                                };
                              });
                            })
                          }
                        >
                          <Shield size={14} aria-hidden />
                          {rec.protect ? t("Protected") : t("Protect")}
                        </Button>
                        <Button
                          size="sm"
                          variant="ghost"
                          disabled={
                            busy ||
                            recordings.loading ||
                            rec.status === "recording" ||
                            Boolean(rec.protect)
                          }
                          onClick={() => deleteRecording(rec)}
                        >
                          {t("Delete")}
                        </Button>
                      </>
                    }
                  />
                );
              })}
            </ul>
            {!searchRecordings && (page?.next || previous.length > 0) && (
              <div className="flex flex-wrap justify-end gap-2 border-t border-border px-4 py-3">
                <Button
                  variant="outline"
                  size="sm"
                  disabled={!previous.length || recordings.loading || busy}
                  onClick={() => {
                    setCursor(previous.at(-1)!);
                    setPrevious(previous.slice(0, -1));
                  }}
                >
                  {t("Previous")}
                </Button>
                <Button
                  variant="outline"
                  size="sm"
                  disabled={!page?.next || recordings.loading || busy}
                  onClick={() => {
                    setPrevious([...previous, cursor]);
                    setCursor(page!.next!);
                  }}
                >
                  {t("Next")}
                </Button>
              </div>
            )}
          </>
        )}
      </section>
      {editing && (tab === "rules" || !editing.id) && (
        <DVRRuleDrawer
          rule={editing}
          channels={channels}
          close={() => onEdit()}
          saved={() => {
            onEdit();
            void Promise.all([
              rules.reload(),
              jobs.reload(),
              recordings.reload(),
              storage.reload(),
            ]);
          }}
        />
      )}
    </div>
  );
}
