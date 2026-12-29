import { confirmDialog, toast } from "@braedonsaunders/appkit-ui";
import { useId } from "react";
import { Link } from "react-router-dom";
import { t, tn } from "../../i18n";
import { keepOffLine, keptListWords, keptListsApi, troubleLine } from "../../lib/keptLists";
import { KeepListButton, keepListReadout } from "./KeepList";
import { Option } from "./KeepListChoice";
import { KeepListDrawer } from "./KeepListDrawer";
import { useKeptList } from "./useKeptList";

type Mode = "nothing" | "ask" | "keep";

/**
 * What happens with what a viewer adds to their watchlist, in one choice: nothing, a
 * question to whoever can answer, or it is kept. The last one is the list of a watchlist
 * with its drawer.
 */
export function WatchlistKeeping({ source }: { source: string }) {
  const id = useId();
  const view = useKeptList(source);
  const { list, manage, writing } = view;
  const asking = view.data?.asking?.[0];
  if (!view.shown && !asking && !view.open) return null;
  const mode: Mode = list?.on ? "keep" : asking ? "ask" : "nothing";
  if (!manage && mode === "nothing") return null;
  const off = view.data?.missing.includes("keep") ?? false;

  const choose = async (next: Mode) => {
    if (next === mode) return;
    if (next === "keep") {
      view.setOpen(true);
      return;
    }
    if (mode !== "nothing") {
      const ok = await confirmDialog(
        mode === "keep"
          ? {
              title: t("Stop keeping these titles?"),
              message: [
                t("What has no copy is let go, and nothing more is looked for."),
                t("Copies stay."),
              ].join(" "),
              confirmLabel: t("Stop keeping"),
            }
          : {
              title: t("Stop asking?"),
              message: t("Open requests stay until you answer them."),
              confirmLabel: t("Stop asking"),
            },
      );
      if (!ok) return;
    }
    await view.write(async () => {
      try {
        if (next === "ask") await keptListsApi.ask(source, true);
        else if (list?.on) await keptListsApi.stop(list.id);
        else await keptListsApi.ask(source, false);
      } catch (e) {
        toast.error(keptListWords(e));
      }
      await view.refresh();
    });
  };

  const { value, detail } = keepListReadout(view);
  const lines =
    mode === "keep"
      ? [value, detail]
      : asking
        ? [
            asking.gathering
              ? t("Waiting for the starting list")
              : t("What was on it before is not asked for."),
            asking.waiting
              ? tn(
                  asking.waiting,
                  "{count} more waits, because ten are open.",
                  "{count} more wait, because ten are open.",
                )
              : "",
            troubleLine(asking),
          ]
        : [];
  return (
    <div className="space-y-2 rounded-lg border border-border bg-surface p-3 text-sm">
      <fieldset disabled={!manage || writing}>
        <legend className="float-left mb-1 w-full font-medium text-fg">
          {t("What is added to this watchlist")}
        </legend>
        <div className="clear-both">
          <Option
            name={id}
            checked={mode === "nothing"}
            disabled={!manage}
            onSelect={() => void choose("nothing")}
          >
            {t("Do nothing")}
          </Option>
          <Option
            name={id}
            checked={mode === "ask"}
            disabled={!manage || off}
            describedBy={off ? `${id}-off` : undefined}
            onSelect={() => void choose("ask")}
          >
            {t("Ask me before it is kept")}
          </Option>
          {off ? (
            <p id={`${id}-off`} className="mb-2 ml-7 break-words text-xs text-fg-muted">
              {keepOffLine()}
            </p>
          ) : null}
          <Option
            name={id}
            checked={mode === "keep"}
            disabled={!manage}
            onSelect={() => void choose("keep")}
          >
            {t("Keep it")}
          </Option>
        </div>
      </fieldset>
      {lines.map((line) =>
        line ? (
          <p key={line} className="break-words text-xs text-fg-muted">
            {line}
          </p>
        ) : null,
      )}
      {mode === "keep" ? <KeepListButton view={view} /> : null}
      {mode === "ask" ? (
        <Link
          to="/releases/pinned"
          className="inline-flex min-h-10 items-center font-medium text-fg underline underline-offset-2"
        >
          {t("Open requests")}
        </Link>
      ) : null}
      {view.open ? <KeepListDrawer view={view} onClose={() => view.setOpen(false)} /> : null}
    </div>
  );
}
