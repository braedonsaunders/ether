import { Button, EmptyState } from "@braedonsaunders/appkit-ui";
import { BookmarkCheck, RefreshCw } from "lucide-react";
import { useCallback, useEffect, useRef, useState } from "react";
import { Link, useSearchParams } from "react-router-dom";
import { useAppOptional } from "../../app-context";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { Section } from "../../components/layout";
import { t } from "../../i18n";
import { ADMIN_ROUTES, adminsCanOpen } from "../../lib/admins";
import { ApiError } from "../../lib/api";
import {
  DUE_SLACK_MS,
  POLL_FOR_MS,
  POLL_MAX_CARDS,
  POLL_MS,
  keptAccess,
  keptApi,
  keptName,
  keptTitleParam,
  pollPlan,
  type KeptKeep,
  type KeptPage,
  type KeptTitle,
} from "../../lib/kept";
import { KeptCard } from "./KeptCard";

const KEPT_PAGE = 25;
const BACKOFF_MS = 60_000;
/** A page read that has not answered by then is aborted and counts as failed. */
const READ_TIMEOUT_MS = 20_000;
const MAX_TIMER = 2 ** 31 - 1;

/** A plain line for an answer that is not a fault of the page. */
function plainError(e: unknown, one: boolean): string | null {
  if (!(e instanceof ApiError)) return null;
  switch (e.code) {
    case "keep_upgrading":
      return t("Keep is finishing an upgrade. Try again shortly.");
    case "keep_unavailable":
      return t("Keep is not available on this server.");
    case "kind_not_supported":
      return t("Only films and episodes can be kept for now.");
  }
  if (e.status === 403) return t("Seeing kept titles needs Sources access.");
  if (e.status === 404 && one) return t("This title is not kept.");
  return null;
}

function useHidden() {
  const [hidden, setHidden] = useState(() => document.visibilityState === "hidden");
  useEffect(() => {
    const on = () => setHidden(document.visibilityState === "hidden");
    document.addEventListener("visibilitychange", on);
    return () => document.removeEventListener("visibilitychange", on);
  }, []);
  return hidden;
}

/** How a card read ended; only a successful read spends a timed wait. */
type ReadResult = "ok" | "gone" | "failed" | "skipped";

/** One card read in flight: abort it, or wait for how it ended. */
type Read = { ctl: AbortController; done: Promise<ReadResult> };

/** A read's own signal: aborted with its view, or after READ_TIMEOUT_MS. */
function timedSignal(view: AbortSignal) {
  const ctl = new AbortController();
  let timedOut = false;
  const stop = () => ctl.abort();
  view.addEventListener("abort", stop);
  const timer = window.setTimeout(() => {
    timedOut = true;
    ctl.abort();
  }, READ_TIMEOUT_MS);
  return {
    ctl,
    timedOut: () => timedOut,
    /** The request, ended by this signal even if the request ignores it. */
    run<T>(request: Promise<T>): Promise<T> {
      return new Promise<T>((resolve, reject) => {
        const quit = () => reject(new DOMException("Aborted", "AbortError"));
        if (ctl.signal.aborted) quit();
        ctl.signal.addEventListener("abort", quit, { once: true });
        request.then(resolve, reject);
      });
    },
    done: () => {
      window.clearTimeout(timer);
      view.removeEventListener("abort", stop);
    },
  };
}

/**
 * Kept films and episodes, read a page at a time by the API's cursor. Only
 * working cards are read again (bounded), and a timed wait once at its next
 * run; nothing refreshes while the page is hidden.
 *
 * Every read belongs to the view it was started for (list, attention or one
 * title, and the Refresh that loaded it): changing view aborts it, and its
 * answer is dropped. Each card has at most one read in flight, and only its
 * newest read counts.
 */
export function KeptTab() {
  const admins = useAppOptional()?.boot.admins;
  const { manage } = keptAccess(admins);
  const [params] = useSearchParams();
  const titles = params.getAll("title");
  const focus = titles.length > 1 ? null : keptTitleParam(titles[0] ?? null);
  const attentionView = !focus && params.get("attention") === "1";
  const hidden = useHidden();

  const [cards, setCards] = useState<KeptKeep[] | null>(null);
  const [next, setNext] = useState<string | undefined>();
  const [signal, setSignal] = useState<Pick<KeptPage, "attention" | "attentionPending">>({});
  const [error, setError] = useState<unknown>(null);
  const [notes, setNotes] = useState<string[]>([]);
  const [opened, setOpened] = useState<ReadonlySet<string>>(new Set());
  // Cards whose last read carried details, or whose details read failed.
  const [loaded, setLoaded] = useState<ReadonlyMap<string, true | "failed">>(new Map());
  const [revision, setRevision] = useState(0);
  const [more, setMore] = useState(false);
  const [pollStart, setPollStart] = useState<number | null>(null);
  const [backoffUntil, setBackoffUntil] = useState(0);
  const [tick, setTick] = useState(0);
  // The view now shown; a new object on every change, aborted when left.
  const view = useRef<AbortController | null>(null);
  const armed = useRef(new Set<string>());
  const inflight = useRef(new Map<string, Read>());
  // The view the shown cards were loaded for; actions on them act in it.
  const [cardsView, setCardsView] = useState<AbortController | null>(null);
  const seq = useRef(new Map<string, number>());
  const round = useRef<object | null>(null);
  const openedRef = useRef(opened);
  openedRef.current = opened;
  const cardsRef = useRef(cards);
  cardsRef.current = cards;

  useEffect(() => {
    const ctl = new AbortController();
    view.current = ctl;
    armed.current = new Set();
    inflight.current = new Map();
    seq.current = new Map();
    round.current = null;
    setCards(null);
    setCardsView(null);
    setNext(undefined);
    setSignal({});
    setError(null);
    setNotes([]);
    setOpened(new Set(focus ? [focus] : []));
    setLoaded(new Map());
    setMore(false);
    setPollStart(null);
    setBackoffUntil(0);
    if (focus !== null)
      void (async () => {
        try {
          const page = focus
            ? await keptApi.title(focus, manage, ctl.signal)
            : await keptApi.list({ attention: attentionView, limit: KEPT_PAGE }, ctl.signal);
          if (view.current !== ctl) return;
          setCards(page.keeps);
          setCardsView(ctl);
          setNext(page.next);
          setSignal(
            focus ? {} : { attention: page.attention, attentionPending: page.attentionPending },
          );
          setLoaded(new Map(focus && manage ? [[focus, true]] : []));
        } catch (e) {
          if (view.current === ctl) setError(e);
        }
      })();
    return () => {
      ctl.abort();
      // A view left for good: its aborted reads end quietly.
      if (view.current === ctl) view.current = null;
    };
  }, [focus, attentionView, manage, revision]);

  const loadMore = async () => {
    const v = view.current;
    if (!v || !next) return;
    setMore(true);
    const read = timedSignal(v.signal);
    try {
      const page = await read.run(
        keptApi.list({ attention: attentionView, limit: KEPT_PAGE, after: next }, read.ctl.signal),
      );
      if (view.current !== v) return;
      setCards((cs) => {
        const ids = new Set(cs?.map((c) => c.keepId));
        return [...(cs ?? []), ...page.keeps.filter((k) => !ids.has(k.keepId))];
      });
      setNext(page.next);
    } catch (e) {
      if (view.current !== v) return;
      setBackoffUntil(Date.now() + BACKOFF_MS);
      setNotes((n) => [...n, plainError(e, false) ?? t("Could not load more kept titles.")]);
    } finally {
      read.done();
      if (view.current === v) setMore(false);
    }
  };

  // One title read again: replaced in place, or dropped when it is no
  // longer kept. Any other failure, a timeout included, pauses every
  // automatic read for a minute. A read the user asked for (force) replaces
  // one in flight; an automatic read skips a card that is already being read.
  const refresh = useCallback(
    (key: string, force = false, v = view.current): Promise<ReadResult> => {
      if (!v || view.current !== v) return Promise.resolve("skipped");
      const reads = inflight.current;
      const running = reads.get(key);
      if (running && !force) return Promise.resolve("skipped");
      running?.ctl.abort();
      const read = timedSignal(v.signal);
      const n = (seq.current.get(key) ?? 0) + 1;
      seq.current.set(key, n);
      const newest = () => view.current === v && seq.current.get(key) === n;
      const details = manage && openedRef.current.has(key);
      const mark = (value: true | "failed" | null) =>
        setLoaded((m) => {
          const out = new Map(m);
          if (value) out.set(key, value);
          else out.delete(key);
          return out;
        });
      const done = (async (): Promise<ReadResult> => {
        try {
          const fresh = (await read.run(keptApi.title(key, details, read.ctl.signal))).keeps[0];
          if (!newest()) return "skipped";
          if (fresh) setCards((cs) => cs?.map((c) => (c.key === key ? fresh : c)) ?? cs);
          mark(details || null);
          return "ok";
        } catch (e) {
          if (!newest()) return "skipped";
          if (!read.timedOut() && e instanceof ApiError && e.status === 404) {
            const gone = cardsRef.current?.find((c) => c.key === key);
            if (gone)
              setNotes((ns) => [...ns, t("{title} is no longer kept.", { title: keptName(gone) })]);
            setCards((cs) => cs?.filter((c) => c.key !== key) ?? cs);
            return "gone";
          }
          setBackoffUntil(Date.now() + BACKOFF_MS);
          if (details) mark("failed");
          return "failed";
        } finally {
          read.done();
          if (reads.get(key)?.ctl === read.ctl) reads.delete(key);
        }
      })();
      reads.set(key, { ctl: read.ctl, done });
      return done;
    },
    [manage],
  );

  // How the newest read of a card ended, waiting on any read that replaced
  // the one in flight; an action stays busy until then.
  const settle = async (key: string, v: AbortController): Promise<ReadResult> => {
    let last: ReadResult = "skipped";
    for (;;) {
      const read = inflight.current.get(key);
      if (!read || view.current !== v) return last;
      last = await read.done;
    }
  };

  const rows = (cards ?? []).map((c) => c.titles[0]).filter((r): r is KeptTitle => !!r);
  const anyWorking = rows.some((r) => r.working);
  useEffect(() => {
    if (anyWorking && pollStart === null) setPollStart(Date.now());
    if (!anyWorking && pollStart !== null) setPollStart(null);
  }, [anyWorking, pollStart]);
  // Coming back to the page opens a fresh polling window.
  useEffect(() => {
    if (!hidden) setPollStart((p) => (p === null ? p : Date.now()));
  }, [hidden]);

  // One scheduler: one round of reads at a time, at most POLL_MAX_CARDS in
  // it; a backoff holds every automatic read, timed waits included.
  useEffect(() => {
    if (hidden || round.current) return;
    const now = Date.now();
    if (backoffUntil > now) {
      const id = window.setTimeout(() => setTick((x) => x + 1), backoffUntil - now);
      return () => window.clearTimeout(id);
    }
    const windowOpen = pollStart !== null && now - pollStart < POLL_FOR_MS;
    const plan = pollPlan(rows, { now, hidden, windowOpen, armed: armed.current });
    const workWait = plan.working.length ? POLL_MS : Infinity;
    const dueWait = plan.due ? Math.max(0, plan.due.at - now) + DUE_SLACK_MS : Infinity;
    const wait = Math.min(workWait, dueWait);
    if (wait > MAX_TIMER) return;
    const id = window.setTimeout(() => {
      const work = workWait === wait ? plan.working : [];
      const due = plan.due && dueWait === wait ? plan.due : undefined;
      const room = Math.max(0, POLL_MAX_CARDS - work.length);
      const dueKeys = due ? due.keys.slice(0, room) : [];
      const token = {};
      round.current = token;
      void Promise.all([
        ...work.map((key) => refresh(key)),
        ...dueKeys.map(async (key, i) => {
          const result = await refresh(key);
          if (result === "ok" || result === "gone") armed.current.add(due!.marks[i]!);
        }),
      ]).finally(() => {
        if (round.current !== token) return;
        round.current = null;
        setTick((x) => x + 1);
      });
    }, wait);
    return () => window.clearTimeout(id);
    // rows is derived from cards.
  }, [cards, hidden, pollStart, backoffUntil, tick, refresh]);

  const reload = () => setRevision((r) => r + 1);
  const toggle = (key: string) => {
    const open = !opened.has(key);
    const nextOpened = new Set(opened);
    if (open) nextOpened.add(key);
    else nextOpened.delete(key);
    setOpened(nextOpened);
    openedRef.current = nextOpened;
    // Details are read when a manager opens a card that has none.
    if (open && manage && loaded.get(key) !== true) void refresh(key, true);
  };
  // An action's follow-up read happens only in the view the card was
  // shown in; it answers whether the card now shows what followed.
  const changed = async (key: string): Promise<boolean> => {
    const v = cardsView;
    if (!v || view.current !== v) return true;
    setPollStart(null);
    void refresh(key, true, v);
    return (await settle(key, v)) !== "failed";
  };
  const retryDetails = async (key: string) => {
    setLoaded((m) => {
      const out = new Map(m);
      out.delete(key);
      return out;
    });
    await refresh(key, true, cardsView ?? undefined);
  };
  const removed = async (key: string, stillKept: boolean): Promise<boolean> => {
    const v = cardsView;
    if (!v || view.current !== v) return true;
    if (!stillKept) {
      setCards((cs) => cs?.filter((c) => c.key !== key) ?? cs);
      return true;
    }
    // The caller's reason is gone whatever the next read says.
    setCards((cs) => cs?.map((c) => (c.key === key ? { ...c, mine: false } : c)) ?? cs);
    void refresh(key, true, v);
    return (await settle(key, v)) !== "failed";
  };
  const canOpen = (href: string) => adminsCanOpen(admins, ADMIN_ROUTES, href);
  const expired = pollStart !== null && Date.now() - pollStart >= POLL_FOR_MS;
  const plain = error ? plainError(error, !!focus) : null;
  const showMore = !!next && !focus;

  return (
    <Section
      title={t("Kept titles")}
      actions={
        <Button variant="outline" onClick={reload}>
          <RefreshCw size={14} aria-hidden /> {t("Refresh")}
        </Button>
      }
    >
      {focus === null ? (
        <EmptyState icon={<BookmarkCheck />} title={t("This link does not name one title")} />
      ) : null}
      {focus !== undefined || attentionView ? (
        <p className="mb-3 text-sm">
          <Link to="/releases/kept" className="text-fg underline">
            {t("Show all kept titles")}
          </Link>
        </p>
      ) : signal.attention ? (
        <p className="mb-3 text-sm">
          <Link to="/releases/kept?attention=1" className="text-fg underline">
            {t("Show titles that need you")}
          </Link>
        </p>
      ) : null}
      {notes.map((n, i) => (
        <p key={i} role="status" className="mb-2 text-sm text-fg">
          {n}
        </p>
      ))}
      {expired ? (
        <p role="status" className="mb-2 text-sm text-fg-muted">
          {t("Stopped checking for changes. Refresh to see the latest.")}
        </p>
      ) : null}
      {focus === null ? null : plain ? (
        <p className="text-sm text-fg">{plain}</p>
      ) : error ? (
        <ErrorPanel error={error} onRetry={reload} />
      ) : !cards ? (
        <LoadingRows rows={3} />
      ) : cards.length === 0 && !showMore ? (
        <EmptyState
          icon={<BookmarkCheck />}
          title={
            focus
              ? t("This title is not kept.")
              : attentionView
                ? t("Nothing needs you right now.")
                : t("Nothing is kept yet.")
          }
        />
      ) : (
        <div className="space-y-3">
          {cards.length ? (
            <ul className="space-y-3" aria-label={t("Kept titles")}>
              {cards.map((k) => (
                <li key={k.keepId}>
                  <KeptCard
                    keep={k}
                    manage={manage}
                    open={opened.has(k.key)}
                    loaded={loaded.get(k.key) ?? false}
                    onToggle={() => toggle(k.key)}
                    canOpen={canOpen}
                    onChanged={changed}
                    onRetryDetails={retryDetails}
                    onRemoved={removed}
                  />
                </li>
              ))}
            </ul>
          ) : null}
          {showMore ? (
            <Button
              variant="outline"
              className="w-full"
              disabled={more}
              onClick={() => void loadMore()}
            >
              {t("Show more kept titles")}
            </Button>
          ) : null}
        </div>
      )}
    </Section>
  );
}
