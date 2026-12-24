import { Button } from "@braedonsaunders/appkit-ui";
import { BookmarkPlus, Bookmark } from "lucide-react";
import { createContext, useContext } from "react";
import { t } from "../../i18n";
import { keptListLine, troubleLine } from "../../lib/keptLists";
import { KeepListDrawer } from "./KeepListDrawer";
import { useKeptList, type KeptListView } from "./useKeptList";

/** What a page says of a list in one line, and what is wrong with it in another. */
export function keepListReadout({ data, list }: KeptListView): { value: string; detail?: string } {
  if (!data) return { value: t("Could not be read") };
  return {
    value: keptListLine(list),
    detail: list?.on ? (troubleLine(list) ?? undefined) : undefined,
  };
}

/** Opens the list's drawer. Whoever may not change lists has it for one that is on. */
export function KeepListButton({ view }: { view: KeptListView }) {
  if (!view.shown || (!view.manage && !view.list?.on)) return null;
  return (
    <Button
      variant="outline"
      size="sm"
      className="max-md:min-h-10"
      aria-haspopup="dialog"
      aria-expanded={view.open}
      onClick={() => view.setOpen(true)}
    >
      {view.list?.on ? (
        <>
          <Bookmark size={14} aria-hidden /> {t("Kept titles")}
        </>
      ) : (
        <>
          <BookmarkPlus size={14} aria-hidden /> {t("Keep titles")}
        </>
      )}
    </Button>
  );
}

/** The list that the page around it keeps, for a button among actions that come from elsewhere. */
export const KeptListContext = createContext<KeptListView | null>(null);

export function KeepListAction() {
  const view = useContext(KeptListContext);
  return view ? <KeepListButton view={view} /> : null;
}

/** One list as a row of its own: its state and the button. */
export function KeepList({ source }: { source: string }) {
  const view = useKeptList(source);
  if (!view.shown && !view.open) return null;
  const { value, detail } = keepListReadout(view);
  return (
    <div
      role="group"
      aria-label={t("Kept titles")}
      className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2 rounded-lg border border-border bg-surface p-3"
    >
      <div className="min-w-0 text-sm">
        <p className="font-medium text-fg">{t("Kept titles")}</p>
        <p className="mt-0.5 break-words text-xs text-fg-muted">{value}</p>
        {detail ? <p className="mt-0.5 break-words text-xs text-fg-muted">{detail}</p> : null}
      </div>
      <KeepListButton view={view} />
      {view.open ? <KeepListDrawer view={view} onClose={() => view.setOpen(false)} /> : null}
    </div>
  );
}
