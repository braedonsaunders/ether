import { Check } from "lucide-react";

/** Cards to choose one from, or several where `value` is a list. */
export function PickList({
  items,
  value,
  onPick,
  label,
}: {
  items: { id: string; name: string; hint: string }[];
  value?: string | string[];
  onPick: (id: string) => void;
  label: string;
}) {
  const several = Array.isArray(value);
  return (
    <div
      role={several ? "group" : "radiogroup"}
      aria-label={label}
      className="grid gap-2 sm:grid-cols-2"
    >
      {items.map((p) => {
        const on = several ? value.includes(p.id) : p.id === value;
        return (
          <button
            key={p.id}
            type="button"
            role={several ? "checkbox" : "radio"}
            aria-checked={on}
            onClick={() => onPick(p.id)}
            className={`flex items-start justify-between gap-2 rounded-lg border px-3 py-2 text-left transition-colors max-md:min-h-11 ${
              on ? "border-primary/50 bg-primary/5" : "border-border hover:border-border-strong"
            }`}
          >
            <span className="min-w-0">
              <span className="block text-sm font-medium text-fg">{p.name}</span>{" "}
              {p.hint ? <span className="block text-xs text-fg-muted">{p.hint}</span> : null}
            </span>
            {on ? <Check size={15} className="mt-0.5 shrink-0 text-primary" /> : null}
          </button>
        );
      })}
    </div>
  );
}
