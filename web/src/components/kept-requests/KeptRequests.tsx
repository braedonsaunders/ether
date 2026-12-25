import { Button, Spinner } from "@braedonsaunders/appkit-ui";
import { Inbox } from "lucide-react";
import { useEffect, useRef, useState, type ReactNode } from "react";
import { useAppOptional } from "../../app-context";
import { t, tn } from "../../i18n";
import { useAsync, useInterval } from "../../lib/hooks";
import { keepIsHidden, keptListAccess } from "../../lib/keptLists";
import {
  REQUESTS_PAGE,
  keptRequestsApi,
  type KeptRequest,
  type KeptRequestsAnswer,
} from "../../lib/keptRequests";
import { Drawer } from "../Drawer";
import { ErrorPanel } from "../feedback";
import { AnsweredRequest, OpenRequest } from "./RequestRow";

const POLL_MS = 30_000;

/**
 * What people ask for, behind one button. It knows nothing of the page around it, and shows
 * nothing until somebody has asked.
 */
export function KeptRequests() {
  const { view, manage } = keptListAccess(useAppOptional()?.boot.admins, "");
  const [pages, setPages] = useState(1);
  const waiting = useAsync(
    (signal) => (view ? keptRequestsApi.pages("open", pages, signal) : Promise.resolve(undefined)),
    [view, pages],
  );
  const some = useAsync(
    (signal) => (view ? keptRequestsApi.list("answered", 1, signal) : Promise.resolve(undefined)),
    [view],
  );
  const [open, setOpen] = useState(false);
  const hidden = !view || keepIsHidden(waiting.error);
  const count = waiting.data?.open ?? 0;
  const none = !count && !some.data?.requests.length;
  // While Keep is off nobody asks for anything.
  const still = none && !open && waiting.data?.off;
  useInterval(waiting.reloadIfIdle, hidden || still ? null : POLL_MS);
  if (!open && (hidden || none)) return null;
  return (
    <div>
      <Button
        variant="outline"
        size="sm"
        className="max-md:min-h-10"
        aria-haspopup="dialog"
        aria-expanded={open}
        onClick={() => {
          setOpen(true);
          waiting.reloadIfIdle();
        }}
      >
        <Inbox size={14} aria-hidden />
        {count ? tn(count, "{count} request", "{count} requests") : t("Requests")}
      </Button>
      {open ? (
        <Drawer
          open
          title={t("Requests")}
          onClose={() => {
            setOpen(false);
            setPages(1);
            void some.reload();
          }}
        >
          <div className="space-y-6 text-sm">
            {waiting.error ? (
              <ErrorPanel error={waiting.error} onRetry={() => void waiting.reload()} />
            ) : !waiting.data ? (
              <Spinner size={18} label={t("Loading")} />
            ) : (
              <Open
                requests={waiting.data.requests}
                profiles={waiting.data.profiles ?? []}
                manage={manage}
                onDone={waiting.reload}
              >
                <ShowMore of={waiting.data} pages={pages} onMore={setPages} />
              </Open>
            )}
            <Answered manage={manage} version={count} onAllowed={waiting.reload} />
          </div>
        </Drawer>
      ) : null}
    </div>
  );
}

function Open({
  requests,
  profiles,
  manage,
  onDone,
  children,
}: {
  requests: KeptRequest[];
  profiles: string[];
  manage: boolean;
  onDone: () => Promise<unknown>;
  children: ReactNode;
}) {
  // What is on the screen of whoever can answer is news no more.
  const seen = useRef(new Set<number>());
  useEffect(() => {
    const ids = requests
      .flatMap(({ id, new: fresh }) => (fresh && !seen.current.has(id) ? [id] : []))
      .slice(0, 100); // as many as one call takes
    if (!manage || !ids.length) return;
    ids.forEach((id) => seen.current.add(id));
    keptRequestsApi.seen(ids).catch(() => ids.forEach((id) => seen.current.delete(id)));
  }, [requests, manage]);
  if (!requests.length) return <p className="text-fg-muted">{t("Nobody is waiting")}</p>;
  return (
    <div>
      <ul className="divide-y divide-border">
        {requests.map((request) => (
          <OpenRequest
            key={request.id}
            request={request}
            profiles={profiles}
            manage={manage}
            onDone={onDone}
          />
        ))}
      </ul>
      {children}
    </div>
  );
}

function Answered({
  manage,
  version,
  onAllowed,
}: {
  manage: boolean;
  /** Changes when something may have been answered. */
  version: number;
  onAllowed: () => Promise<unknown>;
}) {
  const [pages, setPages] = useState(1);
  const state = useAsync(
    (signal) => keptRequestsApi.pages("answered", pages, signal),
    [version, pages],
  );
  const rows = state.data?.requests ?? [];
  if (state.error) return <ErrorPanel error={state.error} onRetry={() => void state.reload()} />;
  if (!rows.length) return null;
  return (
    <section aria-label={t("Answered")} className="space-y-1">
      <h3 className="font-medium text-fg">{t("Answered")}</h3>
      <ul className="divide-y divide-border">
        {rows.map((request) => (
          <AnsweredRequest
            key={request.id}
            request={request}
            manage={manage}
            onAllowed={async () => {
              await state.reload();
              await onAllowed();
            }}
          />
        ))}
      </ul>
      <ShowMore of={state.data} pages={pages} onMore={setPages} />
    </section>
  );
}

function ShowMore({
  of,
  pages,
  onMore,
}: {
  of?: KeptRequestsAnswer;
  pages: number;
  onMore: (pages: number) => void;
}) {
  if (!of?.next) return null;
  const busy = of.requests.length < pages * REQUESTS_PAGE;
  return (
    <Button
      variant="outline"
      size="sm"
      className="max-md:min-h-10"
      aria-disabled={busy}
      onClick={() => (busy ? undefined : onMore(pages + 1))}
    >
      {busy ? <Spinner size={14} label={t("Loading")} /> : null}
      {t("Show more")}
    </Button>
  );
}
