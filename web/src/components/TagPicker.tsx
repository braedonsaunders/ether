import { Badge, Input } from "@braedonsaunders/appkit-ui";
import { X } from "lucide-react";
import { useId, useState } from "react";
import { t } from "../i18n";
import { apiFetch } from "../lib/api";
import { useAsync } from "../lib/hooks";

/** One owner tag in use and how many titles carry it. */
export type OwnerTag = { tag: string; count: number };

/** Every owner tag in use, most used first. */
export function useOwnerTags() {
  return useAsync(
    (signal) =>
      apiFetch<{ tags: OwnerTag[] | null }>("/catalog/tags", { signal }).then((r) => r.tags ?? []),
    [],
  );
}

/** Splits typed text into stored tags: trimmed, lower-case, at most 64 characters. */
export function parseTags(text: string): string[] {
  const out: string[] = [];
  for (const part of text.split(",")) {
    const tag = part.trim().toLowerCase();
    if (tag && [...tag].length <= 64 && !out.includes(tag)) out.push(tag);
  }
  return out;
}

/** Owner tags as removable chips, with suggestions from the tags in use. */
export function TagPicker({
  value,
  onChange,
  ariaLabel,
  suggestions,
  disabled,
}: {
  value: string[];
  onChange: (tags: string[]) => void;
  ariaLabel: string;
  suggestions?: OwnerTag[] | null;
  disabled?: boolean;
}) {
  const listId = useId();
  const [draft, setDraft] = useState("");
  const add = (text: string) => {
    const next = [...value];
    for (const tag of parseTags(text)) if (!next.includes(tag)) next.push(tag);
    if (next.length !== value.length) onChange(next);
    setDraft("");
  };
  return (
    <div className="flex flex-col gap-2">
      {value.length ? (
        <div className="flex flex-wrap gap-1.5">
          {value.map((tag) => (
            <Badge key={tag} variant="secondary" className="gap-1">
              {tag}
              <button
                type="button"
                className="rounded-sm text-fg-muted hover:text-fg"
                aria-label={t("Remove {tag}", { tag })}
                disabled={disabled}
                onClick={() => onChange(value.filter((v) => v !== tag))}
              >
                <X size={12} aria-hidden />
              </button>
            </Badge>
          ))}
        </div>
      ) : null}
      <Input
        list={listId}
        aria-label={ariaLabel}
        value={draft}
        disabled={disabled}
        placeholder={t("Type a tag and press Enter")}
        onChange={(event) => {
          const text = event.currentTarget.value;
          if (text.endsWith(",")) add(text);
          else setDraft(text);
        }}
        onKeyDown={(event) => {
          if (event.key !== "Enter") return;
          event.preventDefault();
          add(draft);
        }}
        onBlur={() => {
          if (draft.trim()) add(draft);
        }}
      />
      <datalist id={listId}>
        {(suggestions ?? [])
          .filter((s) => !value.includes(s.tag))
          .map((s) => (
            <option key={s.tag} value={s.tag} />
          ))}
      </datalist>
    </div>
  );
}
