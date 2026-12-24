import { useCallback, useEffect, useRef, useState } from "react";
import { useAppOptional } from "../../app-context";
import { useAsync } from "../../lib/hooks";
import {
  keepIsHidden,
  keptListAccess,
  keptListsApi,
  offersKeeping,
  type KeptList,
  type KeptListsAnswer,
} from "../../lib/keptLists";

/**
 * Whether one list is kept, for everything on a page that shows it: one read for the
 * button, the line and the drawer. Without a source nothing is asked and nothing shown.
 * `version` changes when the list may be another one now.
 */
export function useKeptList(source: string | undefined, version?: string) {
  const admins = useAppOptional()?.boot.admins;
  const access = source ? keptListAccess(admins, source) : { view: false, manage: false };
  const asked = access.view ? source : undefined;
  const last = useRef<KeptListsAnswer | undefined>(undefined);
  const { data, error, loading, reload, reloadIfIdle, setData } = useAsync(
    async (signal) => {
      if (!asked) return undefined;
      const answer = await keptListsApi.source(asked, signal);
      if (!signal.aborted) last.current = answer;
      return answer;
    },
    [asked, version],
    asked ?? "",
  );
  const [open, setOpen] = useState(false);
  // The page has no list to show any more, as after Back on a phone: its drawer goes too.
  useEffect(() => {
    if (!source) setOpen(false);
  }, [source]);
  const [turn, setTurn] = useState(0);
  /** Reads again, and says what is there now; undefined if it could not be read. */
  const refresh = useCallback(async (): Promise<KeptListsAnswer | undefined> => {
    last.current = undefined;
    setTurn((n) => n + 1);
    await reload();
    return last.current;
  }, [reload]);
  /** Shows the list as a write returned it, until it is read again. */
  const show = useCallback(
    (list: KeptList) => setData((was) => ({ ready: true, missing: [], ...was, lists: [list] })),
    [setData],
  );
  const lock = useRef(false);
  const [writing, setWriting] = useState(false);
  /** One write at a time, whatever drawer began it; another one meanwhile is not made. */
  const write = useCallback(async (send: () => Promise<void>) => {
    if (lock.current) return;
    lock.current = true;
    setWriting(true);
    try {
      await send();
    } finally {
      lock.current = false;
      setWriting(false);
    }
  }, []);
  const list = data?.lists[0];
  return {
    source: source ?? "",
    data,
    list,
    name: data?.source?.name ?? list?.name,
    error,
    loading,
    writing,
    manage: access.manage,
    /** There is something to show: a list that is or could be kept, or a read that failed. */
    shown: !!asked && (data ? offersKeeping(data) : !!error) && !keepIsHidden(error),
    /**
     * What a preview is made beside: when any of it changes, the preview is void. A read that
     * was asked for counts as a change too, for a list can have other titles and as many.
     */
    beside: JSON.stringify([turn, version, list?.on, list?.revision, data?.missing, data?.source]),
    refresh,
    poll: reloadIfIdle,
    show,
    write,
    open,
    setOpen,
  };
}

export type KeptListView = ReturnType<typeof useKeptList>;
