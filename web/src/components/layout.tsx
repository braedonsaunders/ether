import { SubtabNav as AppKitSubtabNav, cn } from "@braedonsaunders/appkit-ui";
import { useRef, type ReactNode, type ComponentProps, type RefObject } from "react";
import { OverflowTabs } from "./OverflowTabs";
import { useNavigate, useParams } from "react-router-dom";
import { t } from "../i18n";
import { useFallbackDocumentTitle } from "../lib/document-title";
import { SavedConfigWarnings } from "./ConfigProblems";

export interface PageTab {
  key: string;
  label: string;
  count?: number;
}

// Keep the header and page content aligned across both scrolling and split pages.
export const pageGutters = "mx-auto w-full max-w-(--breakpoint-2xl) px-4 sm:px-6";

export function PageShell({ className, children }: { className?: string; children: ReactNode }) {
  return (
    <div className={cn("reveal flex min-h-0 min-w-0 flex-1 flex-col bg-bg", className)}>
      {children}
    </div>
  );
}

export function PageBand({
  title,
  leading,
  titleIcon,
  titleBadges,
  subtitle,
  actions,
  status,
  tabs,
}: {
  title: string;
  leading?: ReactNode;
  titleIcon?: ReactNode;
  titleBadges?: ReactNode;
  subtitle?: ReactNode;
  actions?: ReactNode;
  status?: ReactNode;
  tabs?: ReactNode;
}) {
  return (
    <header className="shrink-0 border-b border-border bg-surface">
      <div className={cn(pageGutters, "space-y-2")}>
        <div className="flex min-h-14 flex-wrap items-center justify-between gap-x-4 gap-y-2 py-3">
          <div className="flex min-w-0 flex-[1_1_12rem] items-center gap-2">
            {leading ? <div className="shrink-0">{leading}</div> : null}
            <div className="min-w-0 space-y-1">
              <h1 className="flex items-center gap-2 text-xl font-semibold text-fg sm:text-2xl">
                {titleIcon}
                <span className="truncate">{title}</span>
                {titleBadges ? <span className="flex flex-wrap gap-2">{titleBadges}</span> : null}
              </h1>
              {subtitle ? (
                <p className="hidden text-sm text-fg-muted sm:block">{subtitle}</p>
              ) : null}
            </div>
          </div>
          {actions ? (
            <div className="flex min-w-0 max-w-full flex-wrap items-center gap-2 sm:ml-auto sm:justify-end">
              {actions}
            </div>
          ) : null}
        </div>
        {status}
        {tabs}
      </div>
    </header>
  );
}

/** The primary tab row, shared by scrolling pages and fixed workspaces. */
export function PageTabBar({
  actions,
  overflow = false,
  scrollRoot,
  onSelect,
  ...props
}: ComponentProps<typeof OverflowTabs> & {
  actions?: ReactNode;
  overflow?: boolean;
  scrollRoot?: RefObject<HTMLElement | null>;
}) {
  const root = useRef<HTMLDivElement>(null);
  const select = (key: string) => keepScroll(scrollRoot ?? root, () => onSelect(key));
  return (
    <div ref={root} className="page-tabs flex flex-wrap items-end gap-x-4 gap-y-2">
      <div className="min-w-[min(100%,14rem)] flex-1">
        {overflow ? (
          <OverflowTabs {...props} onSelect={select} />
        ) : (
          <AppKitSubtabNav {...props} tabs={[...props.tabs]} onSelect={select} />
        )}
      </div>
      {actions ? (
        <div className="flex max-w-full shrink-0 flex-wrap items-center gap-2 pb-2">{actions}</div>
      ) : null}
    </div>
  );
}

/**
 * The active tab of a domain page, read from the `:tab` route segment so every
 * tab is deep-linkable (search, health links, notifications all land on it).
 */
export function useRouteTab<K extends string>(tabs: readonly { key: K }[], fallback?: K): K {
  const { tab } = useParams();
  const match = tabs.find((x) => x.key === tab);
  return (match?.key ?? fallback ?? tabs[0]!.key) as K;
}

/**
 * One layout for every multi-section page: header, optional live status strip,
 * URL-backed tabs, then the active tab's content edited in place.
 */
export function DomainPage({
  title,
  description,
  actions,
  status,
  base,
  tabs,
  active,
  tabActions,
  tabHref,
  children,
  className,
  fit = false,
}: {
  title: string;
  description?: string;
  actions?: ReactNode;
  /** Controls for the active tab (filters), on the right of the tab row. */
  tabActions?: ReactNode;
  /** Live state shown above the tabs (health, budgets, now playing). */
  status?: ReactNode;
  /** Route prefix; tabs navigate to `${base}/${key}`. */
  base: string;
  /** Where a tab navigates instead, e.g. to carry a period shared by two tabs. */
  tabHref?: (key: string) => string;
  tabs?: readonly PageTab[];
  active?: string;
  children: ReactNode;
  className?: string;
  /**
   * The active tab fills the viewport height on desktop instead of the page
   * scrolling (dashboards, full-height tables). Children get a flex column
   * that takes the remaining height; give them min heights so a very short
   * window scrolls rather than crushing them.
   */
  fit?: boolean;
}) {
  const navigate = useNavigate();
  const body = useRef<HTMLDivElement>(null);
  const activeKey = active ?? tabs?.[0]?.key;
  const activeTabLabel =
    tabs && tabs.length > 1 && activeKey && activeKey !== "overview" && activeKey !== "flows"
      ? tabs.find((x) => x.key === activeKey)?.label
      : undefined;
  useFallbackDocumentTitle([title, activeTabLabel]);
  return (
    <PageShell className="domain-page">
      <PageBand
        title={title}
        subtitle={description}
        actions={actions}
        status={
          <>
            <SavedConfigWarnings />
            {status}
          </>
        }
        tabs={
          tabs && tabs.length > 1 ? (
            <PageTabBar
              overflow
              scrollRoot={body}
              ariaLabel={t("{page} sections", { page: title })}
              active={active ?? tabs[0]!.key}
              onSelect={(key) => navigate(tabHref?.(key) ?? `${base}/${key}`)}
              tabs={tabs}
              actions={tabActions}
            />
          ) : null
        }
      />
      <div
        ref={body}
        className="domain-page-scroll app-scroll flex min-h-0 flex-1 flex-col overflow-y-auto"
      >
        <div
          className={cn(
            pageGutters,
            "py-4 sm:py-6",
            fit ? "flex flex-1 flex-col lg:min-h-0" : "space-y-6 pb-8 sm:pb-10",
            className,
          )}
        >
          {children}
        </div>
      </div>
    </PageShell>
  );
}

/**
 * A titled block of in-place content. Use AppKit `SettingsSection` +
 * `SettingsRow` for label/control rows; use this for free-form content (lists,
 * previews, tools) that still needs the same card chrome.
 */
export function Section({
  title,
  description,
  actions,
  footer,
  children,
  className,
  bodyClassName,
  id,
}: {
  title?: ReactNode;
  description?: ReactNode;
  actions?: ReactNode;
  footer?: ReactNode;
  children: ReactNode;
  className?: string;
  bodyClassName?: string;
  id?: string;
}) {
  return (
    <section
      id={id}
      aria-label={typeof title === "string" ? title : undefined}
      className={cn("overflow-hidden rounded-xl border border-border bg-surface", className)}
    >
      {title || description || actions ? (
        <div className="flex flex-wrap items-start justify-between gap-3 border-b border-border px-5 py-4">
          <div className="min-w-0">
            {title ? <h2 className="text-sm font-semibold text-fg">{title}</h2> : null}
            {description ? (
              <p className="mt-0.5 max-w-2xl text-sm text-fg-muted">{description}</p>
            ) : null}
          </div>
          {actions ? (
            <div className="flex shrink-0 flex-wrap items-center gap-2">{actions}</div>
          ) : null}
        </div>
      ) : null}
      <div className={bodyClassName ?? "space-y-4 px-5 py-4"}>{children}</div>
      {footer ? (
        <div className="flex flex-wrap items-center justify-end gap-2 border-t border-border bg-bg-subtle px-5 py-3">
          {footer}
        </div>
      ) : null}
    </section>
  );
}

// All page tabs share spacing and retain their scroll container during selection.
/**
 * Run a tab switch without moving the viewport: every scroll ancestor of
 * `root` keeps its offset, and Chrome's scroll anchoring is turned off on the
 * app scroller so a shorter panel can't pull the page to the top.
 */
function keepScroll(root: RefObject<HTMLElement | null>, change: () => void) {
  const positions: [HTMLElement, number][] = [];
  let node: HTMLElement | null = root.current;
  while (node) {
    if (node.classList.contains("app-scroll")) node.style.overflowAnchor = "none";
    positions.push([node, node.scrollTop]);
    node = node.parentElement;
  }
  change();
  requestAnimationFrame(() => {
    for (const [element, top] of positions) element.scrollTop = top;
  });
}

export function SubtabNav({
  actions,
  className,
  ...props
}: ComponentProps<typeof AppKitSubtabNav> & { actions?: ReactNode }) {
  const root = useRef<HTMLDivElement>(null);
  return (
    <div ref={root} className={cn("mb-6", actions && "flex items-center justify-between gap-3")}>
      <AppKitSubtabNav
        {...props}
        className={cn(actions && "min-w-0", className)}
        onSelect={(key) => keepScroll(root, () => props.onSelect?.(key))}
      />
      {actions ? <div className="flex shrink-0 items-center gap-2">{actions}</div> : null}
    </div>
  );
}

/** URL-backed sections within a page, on the shared sub-tab template. */
export function PageSubtabs({
  active,
  onSelect,
  tabs,
  ariaLabel,
}: {
  active: string;
  onSelect: (key: string) => void;
  tabs: PageTab[];
  ariaLabel: string;
}) {
  return <SubtabNav active={active} onSelect={onSelect} tabs={tabs} ariaLabel={ariaLabel} />;
}
