import { Badge, Input } from "@braedonsaunders/appkit-ui";
import { Plus, X } from "lucide-react";
import { useEffect, useState } from "react";
import { t } from "../../i18n";

export type PickableTitle = {
  key: string;
  title: string;
  year?: number;
  type: "movie" | "show";
};

export type PickedTitle = { key: string; label: string };

const name = (item: PickableTitle) => (item.year ? `${item.title} (${item.year})` : item.title);

/** Picks single movies and shows to hide, from what the viewer may see. */
export function HideTitlePicker({
  picked,
  search,
  disabled,
  onChange,
}: {
  picked: PickedTitle[];
  search: (query: string) => Promise<PickableTitle[]>;
  disabled?: boolean;
  onChange: (next: PickedTitle[]) => void;
}) {
  const [text, setText] = useState("");
  const query = text.trim();
  const [found, setFound] = useState<{ query: string; items?: PickableTitle[] }>();
  useEffect(() => {
    if (query.length < 2) return;
    let active = true;
    const timer = setTimeout(() => {
      void search(query)
        .then((items) => {
          if (active) setFound({ query, items });
        })
        .catch(() => {
          if (active) setFound({ query });
        });
    }, 300);
    return () => {
      active = false;
      clearTimeout(timer);
    };
  }, [query, search]);
  const current = query.length >= 2 && found?.query === query ? found : undefined;
  const items = (current?.items ?? []).filter((item) => !picked.some((p) => p.key === item.key));

  return (
    <div className="space-y-2">
      {picked.length > 0 ? (
        <div className="flex flex-wrap gap-1.5">
          {picked.map((item) => (
            <Badge key={item.key} variant="secondary" className="gap-1">
              <span className="max-w-56 truncate">{item.label}</span>
              <button
                type="button"
                disabled={disabled}
                aria-label={t("Remove {name}", { name: item.label })}
                onClick={() => onChange(picked.filter((p) => p.key !== item.key))}
              >
                <X size={12} />
              </button>
            </Badge>
          ))}
        </div>
      ) : null}
      <Input
        value={text}
        disabled={disabled}
        aria-label={t("Search titles")}
        placeholder={t("Search titles")}
        onChange={(e) => setText(e.currentTarget.value)}
      />
      {query.length >= 2 && !current ? (
        <p role="status" className="text-xs text-fg-muted">
          {t("Searching…")}
        </p>
      ) : null}
      {current && !current.items ? (
        <p role="alert" className="text-xs text-danger">
          {t("The request could not be completed. Try again.")}
        </p>
      ) : null}
      {current?.items && items.length === 0 ? (
        <p className="text-xs text-fg-muted">{t("No titles match “{query}”.", { query })}</p>
      ) : null}
      {items.length > 0 ? (
        <ul className="max-h-60 overflow-auto" aria-label={t("Search results")}>
          {items.map((item) => (
            <li key={item.key}>
              <button
                type="button"
                disabled={disabled}
                className="flex w-full items-center gap-2 rounded-md p-1.5 text-left text-sm hover:bg-surface-hover"
                onClick={() => {
                  onChange([...picked, { key: item.key, label: name(item) }]);
                  setText("");
                }}
              >
                <Plus size={14} aria-hidden />
                <span className="min-w-0 flex-1 truncate">{name(item)}</span>
                <span className="text-xs text-fg-muted">
                  {item.type === "movie" ? t("Movie") : t("Show")}
                </span>
              </button>
            </li>
          ))}
        </ul>
      ) : null}
    </div>
  );
}
