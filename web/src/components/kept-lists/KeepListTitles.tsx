import { Button, Spinner } from "@braedonsaunders/appkit-ui";
import { useRef, useState, type ReactNode } from "react";
import { t } from "../../i18n";
import { useAsync } from "../../lib/hooks";
import {
  keptListWords,
  keptListsApi,
  type KeptListTitle,
  type KeptListTitleState,
} from "../../lib/keptLists";
import { ListError } from "./ListError";

type Page = { titles: KeptListTitle[]; next?: string };

/**
 * The titles of a list in one state, a few at first and more on demand. `key` names what
 * they are of: with another one they are read anew. Without an id nothing is read.
 */
export function useListTitles(id: number | undefined, state: KeptListTitleState, key: string) {
  const first = useAsync<Page | undefined>(
    async (signal) =>
      id === undefined ? undefined : keptListsApi.titles(id, state, undefined, signal),
    [],
    id === undefined ? "" : `${id} ${state} ${key}`,
  );
  const [more, setMore] = useState<{ of: Page; pages: Page[]; busy: boolean; error?: string }>();
  // What more titles are being read of: a read that was left does not hold up the next.
  const reading = useRef<Page>(undefined);
  const shown = more && more.of === first.data ? more : undefined;
  const pages = first.data ? [first.data, ...(shown?.pages ?? [])] : [];
  const next = pages.at(-1)?.next;
  const readMore = async () => {
    const of = first.data;
    if (id === undefined || !of || !next || reading.current === of) return;
    reading.current = of;
    const before = shown?.pages ?? [];
    const show = (now: { pages: Page[]; error?: string }) =>
      setMore((was) => (was && was.of !== of ? was : { of, busy: false, ...now }));
    setMore({ of, pages: before, busy: true });
    try {
      const page = await keptListsApi.titles(id, state, next);
      show({ pages: [...before, page] });
    } catch (error) {
      show({ pages: before, error: keptListWords(error) });
    } finally {
      if (reading.current === of) reading.current = undefined;
    }
  };
  return {
    /** The titles are there, and are the ones that were asked for. */
    ready: !!first.data && !first.loading && !first.error,
    titles: pages.flatMap(({ titles }) => titles),
    more: !!next,
    busy: !!shown?.busy,
    moreError: shown?.error,
    error: first.error,
    reload: first.reload,
    readMore,
  };
}

export function KeepListTitles({
  of,
  gone,
  action,
}: {
  of: ReturnType<typeof useListTitles>;
  /** Titles that were taken out since they were read. */
  gone?: ReadonlySet<string>;
  /** What can be done with one title. */
  action?: (title: KeptListTitle) => ReactNode;
}) {
  if (of.error) return <ListError error={of.error} onRetry={() => void of.reload()} />;
  const titles = gone ? of.titles.filter(({ key }) => !gone.has(key)) : of.titles;
  if (!of.ready) return <Spinner size={16} label={t("Loading titles")} />;
  return (
    <div className="space-y-2">
      <ul className="space-y-1 text-fg">
        {titles.map((item) => (
          <li
            key={item.key}
            data-title={item.key}
            className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1"
          >
            <span className="min-w-0 flex-1 basis-40 break-words">
              {item.title ?? t("Unknown title")}
              {item.year ? <span className="text-fg-muted"> ({item.year})</span> : null}
            </span>
            {action?.(item)}
          </li>
        ))}
      </ul>
      {of.moreError ? (
        <p role="alert" className="text-fg">
          {of.moreError}
        </p>
      ) : null}
      {of.more ? (
        <Button
          variant="outline"
          size="sm"
          className="max-md:min-h-10"
          disabled={of.busy}
          onClick={() => void of.readMore()}
        >
          {t("Load more")}
        </Button>
      ) : null}
    </div>
  );
}
