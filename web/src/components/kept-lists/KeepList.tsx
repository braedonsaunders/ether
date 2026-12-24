import { Button } from "@braedonsaunders/appkit-ui";
import { BookmarkPlus, Bookmark } from "lucide-react";
import { createContext, useContext } from "react";
import { t } from "../../i18n";
import { keptListLine, troubleLine } from "../../lib/keptLists";
import type { KeptListView } from "./useKeptList";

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
