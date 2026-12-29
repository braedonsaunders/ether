import { Button, Select, Switch } from "@braedonsaunders/appkit-ui";
import { useId, useState, type ReactNode } from "react";
import { Disclosure } from "../../components/Disclosure";
import { MutationError } from "../../components/feedback";
import { KeepSwitchLink } from "../../components/keep/KeepCard";
import { t, tn } from "../../i18n";
import { apiFetch } from "../../lib/api";
import { formatNumber } from "../../lib/format";
import { useAsync, useInterval } from "../../lib/hooks";
import { keepOffLine } from "../../lib/keptLists";

/** What a Sonarr or Radarr has that Keep can take over, and how far that is. */
export interface ArrKeepAnswer {
  state: "none" | "reading" | "ready" | "running";
  /** Keep is switched off. */
  off?: boolean;
  /** Titles still to do, and how many of them are read and were put off. */
  titles: number;
  read: number;
  waits?: number;
  /** The accounts those wait for, which can't be read. */
  waitsFor?: string[];
  /** No account takes adds. */
  noAdds?: boolean;
  /** Each title is in one of these six. */
  films: number;
  shows: number;
  unmonitored: number;
  idle: number;
  kept: number;
  unrecognized: number;
  episodes: number;
  files: number;
  disk: number;
  unwanted: number;
  /** The history of the server was not read to its end. */
  historyCut?: boolean;
  profiles?: { id: number; name: string; titles: number; profile?: string }[];
  choices?: string[];
  unknown: number;
  leftOut?: {
    name: string;
    year?: number;
    why: "unknown" | "unread";
    episodes?: string[];
    of?: number;
  }[];
  cut?: string[];
}

/** Has Keep take over the titles of a connection: read, looked at, and then confirmed. */
export function ArrKeep({
  connection,
  app,
  disabled,
}: {
  connection: string;
  app: string;
  /** The connection is switched off: an import that is there goes on, and none begins. */
  disabled?: boolean;
}) {
  const path = `/arr-integrations/${encodeURIComponent(connection)}/keep`;
  const answer = useAsync((signal) => apiFetch<ArrKeepAnswer>(path, { signal }), [path]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>();
  const now = answer.data;
  useInterval(
    () => void answer.reload(),
    now?.state === "reading" || now?.state === "running" ? 3000 : null,
  );
  if (!now || ((now.off || disabled) && now.state === "none")) return null;
  const send = async (method: "POST" | "DELETE", to = "", body?: unknown) => {
    setBusy(true);
    setError(undefined);
    try {
      answer.setData(
        await apiFetch<ArrKeepAnswer>(path + to, {
          method,
          body: body === undefined ? undefined : JSON.stringify(body),
        }),
      );
    } catch (e) {
      setError(e);
      void answer.reload();
    } finally {
      setBusy(false);
    }
  };
  const end = (label: string) => (
    <Button
      type="button"
      size="sm"
      variant="outline"
      disabled={busy}
      onClick={() => void send("DELETE")}
    >
      {label}
    </Button>
  );
  return (
    <div className="space-y-3 border-t border-border pt-4 text-sm">
      <h4 className="font-semibold">{t("Keep titles from {app}", { app })}</h4>
      {now.off ? (
        <div>
          <p className="text-warning">{keepOffLine()}</p>
          <KeepSwitchLink />
        </div>
      ) : null}
      {now.state === "none" ? (
        <>
          <p className="text-fg-muted">
            {t(
              "Ether can keep the titles {app} has, with the copies that are on your debrid accounts already. It reads them first, and keeps nothing before you confirm.",
              { app },
            )}
          </p>
          <Button
            type="button"
            size="sm"
            variant="outline"
            disabled={busy}
            onClick={() => void send("POST")}
          >
            {t("Read titles")}
          </Button>
        </>
      ) : null}
      {now.state === "reading" ? (
        <>
          <p role="status">
            {now.read < now.titles
              ? t("Reading titles: {read} of {total}", {
                  read: formatNumber(now.read),
                  total: formatNumber(now.titles),
                })
              : t("Reading where the files came from")}
          </p>
          {end(t("Cancel"))}
        </>
      ) : null}
      {now.state === "running" ? (
        <>
          <p role="status">
            {tn(now.titles, "{count} title still to do", "{count} titles still to do", {
              count: formatNumber(now.titles),
            })}
          </p>
          <p className="text-fg-muted">
            {t(
              "This goes on without this page. Titles that aren't on your accounts are added a few at a time.",
            )}
          </p>
          {now.waits ? (
            <p className="text-fg-muted">
              {tn(
                now.waits,
                "{count} title is tried again later because something didn't answer.",
                "{count} titles are tried again later because something didn't answer.",
                { count: formatNumber(now.waits) },
              )}
              {now.waitsFor?.length ? (
                <>
                  {" "}
                  {t("Waiting for {accounts}, which can't be read now.", {
                    accounts: now.waitsFor.join(", "),
                  })}
                </>
              ) : null}
            </p>
          ) : null}
          {now.noAdds ? <NoAdds /> : null}
          {end(t("Stop"))}
        </>
      ) : null}
      {now.state === "ready" ? (
        <Summary
          now={now}
          app={app}
          busy={busy}
          onConfirm={(choice) => void send("POST", "/confirm", choice)}
          cancel={end(t("Cancel"))}
        />
      ) : null}
      {error ? <MutationError error={error} /> : null}
    </div>
  );
}

function NoAdds() {
  return (
    <p className="text-warning">
      {t("No debrid account takes new torrents now. Titles that aren't on your accounts wait.")}
    </p>
  );
}

function Counts({ of }: { of: [string, number][] }) {
  const some = of.filter(([, n]) => n > 0);
  return some.length ? (
    <dl className="grid grid-cols-[1fr_auto] gap-x-4 gap-y-1">
      {some.map(([label, n]) => (
        <div key={label} className="contents">
          <dt className="text-fg-muted">{label}</dt>
          <dd className="text-end tabular-nums">{formatNumber(n)}</dd>
        </div>
      ))}
    </dl>
  ) : null;
}

function Summary({
  now,
  app,
  busy,
  onConfirm,
  cancel,
}: {
  now: ArrKeepAnswer;
  app: string;
  busy: boolean;
  onConfirm: (choice: { profiles: Record<string, string>; disk: boolean }) => void;
  cancel: ReactNode;
}) {
  const id = useId();
  const [disk, setDisk] = useState(false);
  const [profiles, setProfiles] = useState<Record<string, string>>(() =>
    Object.fromEntries((now.profiles ?? []).map((p) => [p.id, p.profile ?? ""])),
  );
  const counts: [string, number][] = [
    [t("Movies"), now.films],
    [t("Shows"), now.shows],
    [t("Unmonitored, kept only if found"), now.unmonitored],
    [t("Unmonitored, nothing to look for"), now.idle],
    [t("Kept already, left as they are"), now.kept],
    [t("Not recognized"), now.unrecognized],
  ];
  const contents: [string, number][] = [
    [t("Episodes"), now.episodes],
    [t("Files to look for on your accounts"), now.files],
    [t("Files of unmonitored titles, kept only if found"), now.unwanted],
    [t("Only on a disk"), now.disk],
  ];
  const leftOut = now.leftOut ?? [];
  const more = now.unknown - leftOut.length;
  return (
    <>
      <Counts of={counts} />
      <Counts of={contents} />
      {now.historyCut ? (
        <p>
          {t(
            "{app} didn't answer for all of its history. Some copies can't be found without it. Cancel and read the titles again later to look for them.",
            { app },
          )}
        </p>
      ) : null}
      {now.unknown ? (
        <Disclosure
          label={t("Not recognized, or not all of it: {count}", {
            count: formatNumber(now.unknown),
          })}
        >
          <ul className="max-h-64 space-y-1 overflow-y-auto">
            {leftOut.map((title, i) => (
              <li key={i} className="[overflow-wrap:anywhere]">
                {title.year ? `${title.name} (${title.year})` : title.name}
                {title.episodes?.length ? (
                  <span className="text-fg-muted">
                    {" "}
                    {title.episodes.join(", ")}
                    {(title.of ?? 0) > title.episodes.length
                      ? ` +${formatNumber((title.of ?? 0) - title.episodes.length)}`
                      : null}
                  </span>
                ) : null}
                {title.why === "unread" ? (
                  <span className="text-fg-muted"> {t("Couldn't be read")}</span>
                ) : null}
              </li>
            ))}
            {more > 0 ? <li className="text-fg-muted">+{formatNumber(more)}</li> : null}
          </ul>
        </Disclosure>
      ) : null}
      {now.profiles?.length ? (
        <fieldset className="space-y-2">
          <legend className="mb-1 font-medium">{t("Quality profiles")}</legend>
          {now.profiles.map((p) => (
            <div key={p.id} className="grid items-center gap-1 sm:grid-cols-2 sm:gap-3">
              <label htmlFor={`${id}-${p.id}`} className="[overflow-wrap:anywhere]">
                {p.name || t("Profile {profile}", { profile: p.id })}{" "}
                <span className="text-fg-muted">({formatNumber(p.titles)})</span>
              </label>
              <Select
                id={`${id}-${p.id}`}
                value={profiles[p.id] ?? ""}
                disabled={busy}
                onChange={(e) => setProfiles({ ...profiles, [p.id]: e.currentTarget.value })}
              >
                <option value="">{t("The profile of its library")}</option>
                {now.choices?.map((name) => (
                  <option key={name} value={name}>
                    {name}
                  </option>
                ))}
              </Select>
            </div>
          ))}
          <p className="text-fg-muted">
            {t(
              "Playing goes by the profile of the library, whatever you choose here. Where a kept copy isn't good enough for that one, Ether searches when you play the title.",
            )}
          </p>
        </fieldset>
      ) : null}
      {now.disk ? (
        <label className="flex items-center justify-between gap-3">
          <span>{t("Also get what is only on a disk")}</span>
          <Switch
            checked={disk}
            disabled={busy}
            onChange={(e) => setDisk(e.currentTarget.checked)}
          />
        </label>
      ) : null}
      {now.cut?.length ? (
        <p>
          {t(
            "Ether can't read the whole list of {accounts}. A copy it doesn't see counts as missing.",
            {
              accounts: now.cut.join(", "),
            },
          )}
        </p>
      ) : null}
      {now.noAdds ? <NoAdds /> : null}
      <p className="text-fg-muted">
        {t(
          "What isn't on your accounts is searched for like any missing title. Import lists, tags, folders, naming, blocklists, delay profiles, indexers and minimum availability aren't brought over.",
        )}
      </p>
      <p>
        {t(
          "Switch {app} off afterwards, or both will add titles. Deleting a title with its files there can delete it from your account.",
          { app },
        )}
      </p>
      <div className="flex flex-wrap gap-2">
        <Button
          type="button"
          size="sm"
          disabled={busy}
          onClick={() => onConfirm({ profiles, disk })}
        >
          {t("Keep")}
        </Button>
        {cancel}
      </div>
    </>
  );
}
