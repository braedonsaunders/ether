import { Button, Input, SearchSelect, toast } from "@braedonsaunders/appkit-ui";
import { useId, useState } from "react";
import { t } from "../../../i18n";
import { searchSelectLabels } from "../../../i18n/appkit-labels";
import { api, apiFetch, errorMessage } from "../../../lib/api";
import type { CollectionSpec } from "../../../lib/contract";
import { useAsync } from "../../../lib/hooks";
import { blankSpec } from "../../../lib/rules";
import { parseTags, useOwnerTags } from "../../../components/TagPicker";
import { librariesApi } from "../api";

type Mode = "addTag" | "removeTag" | "collection" | null;

const NEW_COLLECTION = "new";

/** Adds or removes owner tags on titles. */
export function bulkTags(keys: string[], add: string[], remove: string[]) {
  return apiFetch<{ changed: number; skipped?: string[] }>("/catalog/tags/bulk", {
    method: "POST",
    body: JSON.stringify({ keys, add, remove }),
  });
}

/** What a membership edit did. */
export interface MemberEdit {
  collection: CollectionSpec;
  added: number;
  removed: number;
  skipped: number;
}

/** Adds titles to a collection's hand-picked titles, or removes them from it. */
export function editCollectionMembers(collectionId: number, add: string[], remove: string[]) {
  return apiFetch<MemberEdit>(`/collections/${collectionId}/members`, {
    method: "POST",
    body: JSON.stringify({ add, remove }),
  });
}

/** The collection media type that holds every chosen title. */
function mediaTypeFor(keys: string[], types?: Record<string, string>): CollectionSpec["mediaType"] {
  const seen = new Set(keys.map((key) => types?.[key]));
  if (seen.size === 1 && seen.has("movie")) return "movie";
  if (seen.size === 1 && seen.has("show")) return "show";
  return "mixed";
}

/**
 * Actions for chosen titles: add to a collection (or a new one), add or
 * remove a tag and, in a library made from a collection, remove from that
 * library.
 */
export function BulkTitleActions({
  keys,
  types,
  collectionId,
  tags = true,
  onChanged,
  onDone,
}: {
  keys: string[];
  /** Each chosen title's type ("movie" or "show"), when known. */
  types?: Record<string, string>;
  /** The collection a collection-sourced library shows. */
  collectionId?: number;
  /** Offer the tag actions (the title inspector edits tags on its own). */
  tags?: boolean;
  onChanged?: () => void;
  onDone?: () => void;
}) {
  const [mode, setMode] = useState<Mode>(null);
  const [text, setText] = useState("");
  const [target, setTarget] = useState("");
  const [name, setName] = useState("");
  const [busy, setBusy] = useState(false);
  const listId = useId();
  const ownerTags = useOwnerTags();
  const mediaType = mediaTypeFor(keys, types);
  const collections = useAsync(
    (signal) =>
      mode === "collection" ? librariesApi.listCollectionSources(signal) : Promise.resolve([]),
    [mode],
  );
  const choices = (collections.data ?? []).filter(
    (c) =>
      !c.builtIn && (mediaType === "mixed" || c.mediaType === mediaType || c.mediaType === "mixed"),
  );
  const run = async (work: () => Promise<{ message: string; description?: string }>) => {
    setBusy(true);
    try {
      const done = await work();
      toast.success(done.message, done.description ? { description: done.description } : undefined);
      setMode(null);
      setText("");
      setTarget("");
      setName("");
      onChanged?.();
      onDone?.();
      void ownerTags.reload();
    } catch (error) {
      toast.error(errorMessage(error));
    } finally {
      setBusy(false);
    }
  };
  const applyTags = () => {
    const chosen = parseTags(text);
    if (!chosen.length) return;
    void run(async () => {
      await bulkTags(keys, mode === "addTag" ? chosen : [], mode === "removeTag" ? chosen : []);
      return { message: t("Tags updated") };
    });
  };
  const addToCollection = () => {
    if (target === NEW_COLLECTION) {
      const title = name.trim();
      if (!title) return;
      void run(async () => {
        await api.createCollection({
          ...blankSpec(mediaType),
          name: title,
          sources: [{ kind: "titles", keys }],
          sort: "source",
          sortDesc: false,
          limit: 0,
        });
        return { message: t("{count} added to {name}", { count: keys.length, name: title }) };
      });
      return;
    }
    const chosen = choices.find((c) => String(c.id) === target);
    if (!chosen) return;
    void run(async () => {
      const edit = await editCollectionMembers(chosen.id, keys, []);
      return {
        message: t("{count} added to {name}", { count: edit.added, name: chosen.name }),
        description: edit.skipped
          ? t("{count} did not fit this collection", { count: edit.skipped })
          : undefined,
      };
    });
  };
  const toggle = (next: Mode) => setMode((current) => (current === next ? null : next));
  return (
    <>
      <Button size="sm" variant="outline" disabled={busy} onClick={() => toggle("collection")}>
        {t("Add to collection…")}
      </Button>
      {tags ? (
        <>
          <Button size="sm" variant="outline" disabled={busy} onClick={() => toggle("addTag")}>
            {t("Add tag…")}
          </Button>
          <Button size="sm" variant="outline" disabled={busy} onClick={() => toggle("removeTag")}>
            {t("Remove tag…")}
          </Button>
        </>
      ) : null}
      {collectionId ? (
        <Button
          size="sm"
          variant="outline"
          disabled={busy}
          onClick={() =>
            void run(async () => {
              await editCollectionMembers(collectionId, [], keys);
              return { message: t("Removed from this library") };
            })
          }
        >
          {t("Remove from this library")}
        </Button>
      ) : null}
      {mode === "addTag" || mode === "removeTag" ? (
        <form
          className="flex flex-wrap items-center gap-2"
          onSubmit={(event) => {
            event.preventDefault();
            applyTags();
          }}
        >
          <Input
            autoFocus
            list={listId}
            aria-label={mode === "addTag" ? t("Tag to add") : t("Tag to remove")}
            placeholder={t("Tag")}
            value={text}
            disabled={busy}
            onChange={(event) => setText(event.currentTarget.value)}
          />
          <datalist id={listId}>
            {(ownerTags.data ?? []).map((tag) => (
              <option key={tag.tag} value={tag.tag} />
            ))}
          </datalist>
          <Button size="sm" type="submit" disabled={busy || !parseTags(text).length}>
            {t("Apply")}
          </Button>
        </form>
      ) : null}
      {mode === "collection" ? (
        <form
          className="flex flex-wrap items-center gap-2"
          onSubmit={(event) => {
            event.preventDefault();
            addToCollection();
          }}
        >
          <div className="w-56">
            <SearchSelect
              {...searchSelectLabels()}
              value={target}
              onChange={(value) => setTarget(value ?? "")}
              options={[
                { value: NEW_COLLECTION, label: t("New collection…") },
                ...choices.map((c) => ({ value: String(c.id), label: c.name })),
              ]}
              ariaLabel={t("Choose a collection")}
              placeholder={collections.loading ? t("Loading…") : t("Choose a collection")}
              searchable
            />
          </div>
          {target === NEW_COLLECTION ? (
            <Input
              autoFocus
              aria-label={t("Collection name")}
              placeholder={t("Collection name")}
              value={name}
              maxLength={120}
              disabled={busy}
              onChange={(event) => setName(event.currentTarget.value)}
            />
          ) : null}
          <Button
            size="sm"
            type="submit"
            disabled={busy || !target || (target === NEW_COLLECTION && !name.trim())}
          >
            {t("Add")}
          </Button>
        </form>
      ) : null}
    </>
  );
}
