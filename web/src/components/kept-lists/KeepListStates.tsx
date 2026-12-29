import { Button, cn, confirmDialog, toast } from "@braedonsaunders/appkit-ui";
import { ChevronDown } from "lucide-react";
import { useEffect, useId, useRef, useState, type ReactNode } from "react";
import { t, tn } from "../../i18n";
import { ApiError } from "../../lib/api";
import {
  NAMED_STATES,
  keptListsApi,
  type KeptList,
  type KeptListTitle,
  type KeptListTitleState,
  type KeptListsAnswer,
} from "../../lib/keptLists";
import { KeepListTitles, useListTitles } from "./KeepListTitles";

/**
 * One write, and the lists as they are after it if it was made. A refusal is said by whoever
 * has this. `done` is whether the list has what was asked for, for an answer that was lost.
 */
type Act = (
  send: () => Promise<unknown>,
  of?: { done?: (now: KeptListsAnswer) => boolean },
) => Promise<KeptListsAnswer | undefined>;

interface Of {
  list: KeptList;
  manage: boolean;
  busy: boolean;
  act: Act;
}

const isRefusal = (error: unknown, code: string) =>
  error instanceof ApiError && error.code === code;

/** How many titles a list has in each state, each opening its titles. */
export function KeepListStates({
  states,
  ...of
}: Of & { states: { state: KeptListTitleState; label: string }[] }) {
  return (
    <ul className="divide-y divide-border">
      {states.map(({ state, label }) => {
        const count = of.list.titles[state] ?? 0;
        return (
          <StateRow key={state} state={state} label={label} count={count}>
            {state === "left" ? (
              <Left {...of} count={count} />
            ) : (
              <Titles {...of} state={state} count={count} />
            )}
          </StateRow>
        );
      })}
    </ul>
  );
}

/** The titles that left. They are always the ones there are now: they can be let go of. */
function Left({ list, manage, busy, act, count }: Of & { count: number }) {
  const titles = useListTitles(list.id, "left", String(count));
  const alive = useRef(true);
  useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
    };
  }, []);
  const letGo = async () => {
    // What is let go of is what the question said: with more of them it is asked again.
    for (let seen = count, more = false; seen > 0;) {
      const ok = await confirmDialog({
        title: tn(seen, "Let go of {count} title?", "Let go of {count} titles?"),
        message: [
          more ? t("More titles have left the list since.") : "",
          tn(
            seen,
            "This list no longer keeps this title. Nothing is deleted from your accounts.",
            "This list no longer keeps these {count} titles. Nothing is deleted from your accounts.",
          ),
        ]
          .filter(Boolean)
          .join(" "),
        confirmLabel: t("Let go"),
      });
      if (!ok || !alive.current) return;
      more = false;
      const now = await act(
        async () => {
          try {
            const { letGo } = await keptListsApi.letGo(list.id, seen);
            if (letGo) toast.success(tn(letGo, "{count} title let go", "{count} titles let go"));
          } catch (error) {
            if (!isRefusal(error, "list_changed")) throw error;
            more = true;
          }
        },
        { done: ({ lists: [now] }) => !now?.titles.left },
      );
      if (!more || !alive.current) return;
      seen = now?.lists[0]?.titles.left ?? 0;
    }
  };
  return (
    <>
      {manage ? (
        <Button
          variant="outline"
          className="h-auto min-h-9 whitespace-normal max-md:min-h-10"
          disabled={busy}
          onClick={() => void letGo()}
        >
          {tn(count, "Let go of {count} title", "Let go of {count} titles")}
        </Button>
      ) : null}
      <KeepListTitles of={titles} />
    </>
  );
}

/**
 * The titles in another state as they were when they were read: more of them, or fewer, are
 * said and read when somebody wants them, so that no page that was loaded goes by itself.
 */
function Titles({
  list,
  manage,
  busy,
  act,
  state,
  count,
}: Of & { state: KeptListTitleState; count: number }) {
  const [read, setRead] = useState({ turn: 0, count, gone: new Set<string>() });
  const titles = useListTitles(list.id, state, String(read.turn));
  const root = useRef<HTMLDivElement>(null);
  const [next, setNext] = useState<string | null>(null);
  useEffect(() => {
    if (busy || next === null) return;
    const row = root.current?.querySelector<HTMLElement>(`[data-title="${next}"] button`);
    (row ?? root.current?.closest("li")?.querySelector("button"))?.focus();
    setNext(null);
  }, [busy, next]);
  const allow = (key: string) => {
    const shown = titles.titles.map(({ key }) => key).filter((one) => !read.gone.has(one));
    const at = shown.indexOf(key);
    void act(async () => {
      try {
        await keptListsApi.allow(list.id, key);
      } catch (error) {
        // It is not stopped any more: what was asked for is there.
        if (!isRefusal(error, "not_found")) throw error;
      }
      setRead((was) => ({ ...was, count: was.count - 1, gone: new Set(was.gone).add(key) }));
      setNext(shown[at + 1] ?? shown[at - 1] ?? "");
    });
  };
  const allowAgain = ({ key, title }: KeptListTitle) => (
    <Button
      variant="outline"
      size="sm"
      className="h-auto min-h-8 max-w-full whitespace-normal max-md:min-h-10"
      disabled={busy}
      aria-label={t("Allow {title} again", { title: title ?? t("Unknown title") })}
      onClick={() => allow(key)}
    >
      {t("Allow again")}
    </Button>
  );
  return (
    <div ref={root} className="space-y-3">
      {count !== read.count && !busy ? (
        <div className="flex flex-wrap items-center gap-x-3 gap-y-2">
          <p role="status" className="text-fg">
            {t("These titles have changed since they were read.")}
          </p>
          <Button
            variant="outline"
            size="sm"
            className="max-md:min-h-10"
            onClick={() => setRead((was) => ({ turn: was.turn + 1, count, gone: new Set() }))}
          >
            {t("Reload")}
          </Button>
        </div>
      ) : null}
      <KeepListTitles
        of={titles}
        gone={read.gone}
        action={state === "stopped" && manage ? allowAgain : undefined}
      />
    </div>
  );
}

function StateRow({
  state,
  label,
  count,
  children,
}: {
  state: KeptListTitleState;
  label: string;
  count: number;
  children: ReactNode;
}) {
  const [open, setOpen] = useState(false);
  const id = useId();
  const named = NAMED_STATES.has(state);
  const row = (
    <>
      <span className="min-w-0 flex-1 break-words text-fg-muted">{label}</span>{" "}
      <span className="shrink-0 tabular-nums text-fg">
        {tn(count, "{count} title", "{count} titles")}
      </span>
      <ChevronDown
        size={14}
        aria-hidden
        className={cn(
          "shrink-0 text-fg-subtle transition-transform",
          open && "rotate-180",
          !named && "invisible",
        )}
      />
    </>
  );
  const className = "flex min-h-10 w-full items-center gap-3 py-1.5 text-left";
  if (!named) return <li className={className}>{row}</li>;
  return (
    <li>
      <button
        type="button"
        aria-expanded={open}
        aria-controls={open ? id : undefined}
        className={cn(
          className,
          "rounded-md focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50",
        )}
        onClick={() => setOpen(!open)}
      >
        {row}
      </button>
      {open ? (
        <div id={id} className="space-y-3 pb-4 pt-1">
          {children}
        </div>
      ) : null}
    </li>
  );
}
