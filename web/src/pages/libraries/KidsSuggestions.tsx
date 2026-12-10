import { Button, Checkbox, Select, toast } from "@braedonsaunders/appkit-ui";
import { Sparkles } from "lucide-react";
import { useEffect, useState } from "react";
import { Artwork } from "../../components/Artwork";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { t, tn } from "../../i18n";
import { apiFetch, errorMessage } from "../../lib/api";
import { useAsync } from "../../lib/hooks";
import { KIDS_AGES } from "../viewers/KidsAccount";
import { bulkTags } from "./browser/BulkTitleActions";
import type { Library } from "./api";

// Suggested titles for the Kids libraries (rule "Tag is kids"). The server
// lists popular family, animation and kids titles rated for the age group
// that are not tagged yet; the owner picks and tags them. Nothing is tagged
// on its own.

/** The owner tag a Kids library shows. */
export const KIDS_TAG = "kids";

/** Below this many titles a Kids library offers suggestions on its page. */
export const SMALL_KIDS_LIBRARY = 24;

/** Titles fetched per page of suggestions (the server allows up to 500). */
const PAGE = 100;

export type KidsSuggestion = {
  key: string;
  type: string;
  title: string;
  year?: number;
  poster?: string;
  contentRating?: string;
};

type SuggestionPage = {
  items: KidsSuggestion[];
  total: number;
  hasMore: boolean;
  nextOffset: number;
};

/** The media type of a Kids library: one rule group that shows exactly the kids tag. */
export function kidsLibraryType(
  lib: Pick<Library, "source" | "mediaType" | "rules" | "collectionId">,
): "movie" | "show" | null {
  if (lib.source !== "catalogue" || lib.collectionId) return null;
  if (lib.mediaType !== "movie" && lib.mediaType !== "show") return null;
  const [group, ...otherGroups] = lib.rules ?? [];
  if (!group || otherGroups.length || (group.action ?? "show") !== "show") return null;
  const [rule, ...otherRules] = group.rules;
  if (!rule || otherRules.length || rule.field !== "tag") return null;
  if (rule.op !== "in" && rule.op !== "is") return null;
  const values = Array.isArray(rule.value) ? rule.value : [rule.value];
  return values.length === 1 && String(values[0]).trim().toLowerCase() === KIDS_TAG
    ? lib.mediaType
    : null;
}

/** One page of suggestions for a media type and age group. */
export function fetchKidsSuggestions(
  type: "movie" | "show",
  age: string,
  offset: number,
  signal?: AbortSignal,
) {
  const q = new URLSearchParams({ type, age, offset: String(offset), limit: String(PAGE) });
  return apiFetch<SuggestionPage>(`/safety/viewers/kids/suggestions?${q}`, { signal });
}

/** How many titles a library shows, or null while unknown. */
export function useLibraryTitleCount(libraryId: number, enabled: boolean, version: number) {
  return useAsync(
    async (signal) => {
      if (!enabled) return null;
      const result = await apiFetch<{ total: number; pending: boolean }>(
        `/catalog/browse?${new URLSearchParams({ libraryId: String(libraryId), countOnly: "1" })}`,
        { method: "POST", signal },
      );
      return result.pending ? null : result.total;
    },
    [libraryId, enabled, version],
  );
}

/**
 * On a Kids library that is empty or small, a note with the suggested
 * titles button.
 */
export function KidsSuggestionsNotice({
  count,
  onOpen,
}: {
  count: number | null | undefined;
  onOpen: () => void;
}) {
  if (count == null || count >= SMALL_KIDS_LIBRARY) return null;
  return (
    <div
      role="status"
      className="mx-3 mb-3 mt-3 flex flex-wrap items-center gap-3 rounded-lg border border-border bg-surface px-3.5 py-2.5 text-sm"
    >
      <Sparkles size={15} className="text-fg-muted" aria-hidden />
      <span className="min-w-0 flex-1 text-fg-muted">
        {count === 0
          ? t("This library shows titles tagged kids, and none have that tag yet.")
          : t("This library shows titles tagged kids, and only a few have that tag.")}
      </span>
      <Button size="sm" onClick={onOpen}>
        {t("Suggest titles")}
      </Button>
    </div>
  );
}

/** The suggested titles drawer: an age group, a poster grid with checkboxes and the tag action. */
export function KidsSuggestions({
  open,
  mediaType,
  onClose,
  onTagged,
}: {
  open: boolean;
  mediaType: "movie" | "show";
  onClose: () => void;
  onTagged: (count: number) => void;
}) {
  const [age, setAge] = useState("family");
  const [items, setItems] = useState<KidsSuggestion[]>([]);
  const [selected, setSelected] = useState<Set<string>>(new Set());
  const [busy, setBusy] = useState(false);
  const first = useAsync(
    (signal) =>
      open ? fetchKidsSuggestions(mediaType, age, 0, signal) : Promise.resolve(undefined),
    [open, mediaType, age],
  );
  const [page, setPage] = useState<SuggestionPage | undefined>();
  useEffect(() => {
    if (!first.data) return;
    setPage(first.data);
    setItems(first.data.items);
    // Every batch starts unchecked: the owner checks only titles they looked at,
    // so tagging twice in a row never tags a batch nobody saw.
    setSelected(new Set());
  }, [first.data]);

  const more = async () => {
    if (!page?.hasMore) return;
    setBusy(true);
    try {
      const next = await fetchKidsSuggestions(mediaType, age, page.nextOffset);
      const known = new Set(items.map((x) => x.key));
      const fresh = next.items.filter((x) => !known.has(x.key));
      setItems((list) => [...list, ...fresh]);
      setPage(next);
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };
  const toggle = (key: string) =>
    setSelected((keys) => {
      const next = new Set(keys);
      if (next.has(key)) next.delete(key);
      else next.add(key);
      return next;
    });
  const tag = async () => {
    const keys = items.filter((x) => selected.has(x.key)).map((x) => x.key);
    if (!keys.length) return;
    setBusy(true);
    try {
      const result = await bulkTags(keys, [KIDS_TAG], []);
      toast.success(tn(result.changed, "{count} title tagged kids", "{count} titles tagged kids"));
      onTagged(result.changed);
      void first.reload();
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };

  const total = page?.total ?? 0;
  const loading = first.loading;
  return (
    <Drawer
      open={open}
      onClose={onClose}
      title={t("Suggested titles")}
      description={t(
        "Popular family, animation and kids titles rated for the age group, not tagged kids yet. Check the ones you want, then tag them.",
      )}
      size="lg"
      footer={
        <div className="flex w-full flex-wrap items-center justify-between gap-2">
          <span className="text-xs text-fg-muted">
            {t("{selected} of {total} checked", { selected: selected.size, total })}
          </span>
          <div className="flex gap-2">
            <Button variant="outline" disabled={busy} onClick={onClose}>
              {t("Close")}
            </Button>
            <Button disabled={busy || selected.size === 0} onClick={() => void tag()}>
              {t("Tag selected as kids")}
            </Button>
          </div>
        </div>
      }
    >
      <div className="space-y-4">
        <div className="flex flex-wrap items-center gap-3">
          <Select
            className="w-40"
            aria-label={t("Age group")}
            value={age}
            disabled={busy}
            onChange={(e) => setAge(e.currentTarget.value)}
          >
            {KIDS_AGES.map((o) => (
              <option key={o.value} value={o.value}>
                {o.label}
              </option>
            ))}
          </Select>
          {items.length ? (
            <>
              <Button
                size="sm"
                variant="ghost"
                onClick={() => setSelected(new Set(items.map((x) => x.key)))}
              >
                {t("Check all")}
              </Button>
              <Button size="sm" variant="ghost" onClick={() => setSelected(new Set())}>
                {t("Uncheck all")}
              </Button>
            </>
          ) : null}
        </div>
        {first.error ? (
          <ErrorPanel error={first.error} onRetry={() => void first.reload()} />
        ) : loading ? (
          <LoadingRows rows={3} />
        ) : !items.length ? (
          <p className="text-sm text-fg-muted">
            {t("No titles to suggest for this age group. Every match already has the kids tag.")}
          </p>
        ) : (
          <ul className="grid grid-cols-3 gap-3 sm:grid-cols-4 lg:grid-cols-5">
            {items.map((item) => {
              const checked = selected.has(item.key);
              return (
                <li key={item.key}>
                  <label className="block cursor-pointer space-y-1.5">
                    <div className="relative">
                      <Artwork
                        src={item.poster}
                        alt={item.title}
                        className="aspect-[2/3] w-full overflow-hidden rounded-md"
                      />
                      <span className="absolute start-1.5 top-1.5 rounded bg-background/90 p-0.5">
                        <Checkbox
                          checked={checked}
                          onChange={() => toggle(item.key)}
                          aria-label={item.title}
                        />
                      </span>
                    </div>
                    <span className="block truncate text-xs font-medium" title={item.title}>
                      {item.title}
                    </span>
                    <span className="block text-xs text-fg-muted">
                      {[item.year, item.contentRating].filter(Boolean).join(" · ")}
                    </span>
                  </label>
                </li>
              );
            })}
          </ul>
        )}
        {page?.hasMore ? (
          <Button variant="outline" size="sm" disabled={busy} onClick={() => void more()}>
            {t("Show more")}
          </Button>
        ) : null}
      </div>
    </Drawer>
  );
}
