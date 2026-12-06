import { cn } from "@braedonsaunders/appkit-ui";
import { createContext, useState, type ReactNode } from "react";
import { useFallbackDocumentTitle } from "../lib/document-title";

export const WorkspaceOverlayContext = createContext<HTMLDivElement | null>(null);

/**
 * Full-height studio pages (HomeScreen, Live TV): a one-line header, then
 * controls on the left third and the live result on the right two thirds,
 * each scrolling on its own. Below `lg` the two stack and scroll together.
 */
export function Workspace({
  header,
  leading,
  title,
  titleIcon,
  subtitle,
  actions,
  aside,
  asideLabel,
  asideClassName,
  main,
  mainLabel,
  mainClassName,
  children,
}: {
  header?: ReactNode;
  /** Before the title, such as a small back link. */
  leading?: ReactNode;
  title: string;
  titleIcon?: ReactNode;
  subtitle?: ReactNode;
  actions?: ReactNode;
  aside?: ReactNode;
  asideLabel?: string;
  asideClassName?: string;
  main?: ReactNode;
  mainLabel?: string;
  mainClassName?: string;
  /** Rendered instead of the split (loading, empty and error states). */
  children?: ReactNode;
}) {
  const [overlay, setOverlay] = useState<HTMLDivElement | null>(null);
  useFallbackDocumentTitle([title]);
  return (
    <WorkspaceOverlayContext.Provider value={overlay}>
      <div className="relative flex min-h-0 flex-1 flex-col overflow-x-hidden">
        {header ?? (
          <header className="flex min-h-14 shrink-0 flex-wrap items-center gap-x-4 gap-y-2 border-b border-border bg-surface px-3 py-2.5 sm:px-5">
            <div className="flex min-w-0 flex-1 basis-full items-baseline gap-3 sm:basis-auto">
              {leading ? <div className="shrink-0 self-center">{leading}</div> : null}
              <h1 className="flex min-w-0 shrink-0 items-center gap-2 text-lg font-semibold tracking-tight text-fg">
                {titleIcon}
                {title}
              </h1>
              {subtitle ? (
                <p className="hidden min-w-0 truncate text-sm text-fg-muted md:block">{subtitle}</p>
              ) : null}
            </div>
            {actions ? <div className="flex flex-wrap items-center gap-2">{actions}</div> : null}
          </header>
        )}
        {children ?? (
          <div
            data-workspace-scroll=""
            className="app-scroll min-h-0 flex-1 overflow-x-hidden overflow-y-auto lg:grid lg:grid-cols-3 lg:overflow-hidden"
          >
            <aside
              className={cn(
                "app-scroll flex flex-col border-b border-border bg-bg-subtle lg:col-span-1 lg:min-h-0 lg:overflow-y-auto lg:border-b-0 lg:border-r",
                asideClassName,
              )}
              aria-label={asideLabel}
            >
              {aside}
            </aside>
            <main
              className={cn(
                "app-scroll min-w-0 bg-bg lg:col-span-2 lg:min-h-0 lg:overflow-y-auto",
                mainClassName,
              )}
              aria-label={mainLabel}
            >
              {main}
            </main>
          </div>
        )}
        <div
          ref={setOverlay}
          className="pointer-events-none absolute inset-x-3 bottom-3 z-40 flex justify-center"
        />
      </div>
    </WorkspaceOverlayContext.Provider>
  );
}

/** The pinned top of a workspace panel: toolbar row + sub-tabs, flush to the top. */
export function PanelHead({ children, className }: { children: ReactNode; className?: string }) {
  return (
    <div
      className={cn(
        "sticky top-0 z-20 shrink-0 space-y-2 border-b border-border bg-bg-subtle/95 px-3 pt-3 backdrop-blur sm:px-4",
        className,
      )}
    >
      {children}
    </div>
  );
}
