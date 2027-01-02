import { SettingsNav } from "@braedonsaunders/appkit-ui";
import { ChevronLeft, ChevronRight } from "lucide-react";
import { useEffect, useRef, type ReactNode } from "react";
import { useLocation, useNavigate } from "react-router-dom";
import { useMediaQuery } from "../../lib/hooks";

export type PortalSection = {
  key: string;
  label: string;
  icon: ReactNode;
  /** What is set now, in a few words, on the phone list. */
  value?: string;
  content: ReactNode;
};

/**
 * One tab with several screens, each at its own address below `path`. A phone
 * shows the list and opens one screen at a time; from `md` up the list stands
 * beside the open screen.
 */
export function PortalSections({
  title,
  path,
  open,
  sections,
  foot,
}: {
  title: string;
  path: string;
  /** The open screen; none is the list on a phone and the first screen beside it. */
  open?: string;
  sections: PortalSection[];
  /** Under the list, such as Sign out. */
  foot?: ReactNode;
}) {
  const wide = useMediaQuery("(min-width: 768px)");
  const navigate = useNavigate();
  const location = useLocation();
  const root = useRef<HTMLDivElement>(null);
  const last = useRef(open);

  // On a phone the list and the screen replace each other: focus follows into
  // the screen, and returns to the row it was opened from, also after the
  // browser's own Back.
  useEffect(() => {
    const before = last.current;
    last.current = open;
    if (before === open || wide) return;
    if (open) {
      window.scrollTo(0, 0);
      root.current
        ?.querySelector<HTMLElement>("[data-portal-screen]")
        ?.focus({ preventScroll: true });
    } else {
      root.current?.querySelector<HTMLElement>(`[data-portal-open="${before}"]`)?.focus();
    }
  }, [open, wide]);

  const show = (key: string) => {
    if (key === open) return;
    void navigate(
      { pathname: `${path}/${key}`, search: location.search },
      { state: { portalList: !open } },
    );
  };
  // Leaving a screen the list opened is the browser's Back, so Back never
  // returns into a screen that was just left.
  const back = () => {
    if ((location.state as { portalList?: boolean } | null)?.portalList) void navigate(-1);
    else void navigate({ pathname: path, search: location.search }, { replace: true });
  };

  const current = sections.find((section) => section.key === open);
  if (wide) {
    const shown = current ?? sections[0]!;
    return (
      <div className="grid grid-cols-[13rem_minmax(0,1fr)] gap-6">
        <div className="space-y-3">
          <SettingsNav
            className="[&_button]:py-2.5 [&_button>.truncate]:wrap-anywhere [&_button>.truncate]:whitespace-normal"
            groups={[{ items: sections.map(({ key, label, icon }) => ({ key, label, icon })) }]}
            activeKey={shown.key}
            onSelect={show}
          />
          {foot ? <div className="border-t border-border pt-3">{foot}</div> : null}
        </div>
        <div className="min-w-0 space-y-4">{shown.content}</div>
      </div>
    );
  }
  return (
    <div ref={root}>
      {current ? (
        <div className="space-y-2">
          <button
            type="button"
            onClick={back}
            className="-ms-1 -mt-2 inline-flex min-h-10 items-center gap-1 rounded-md pe-2 text-sm font-medium text-primary focus-visible:outline-2 focus-visible:outline-primary"
          >
            <ChevronLeft size={18} aria-hidden className="rtl:rotate-180" />
            {title}
          </button>
          <div
            role="region"
            aria-label={current.label}
            data-portal-screen
            tabIndex={-1}
            className="space-y-4 outline-none"
          >
            {current.content}
          </div>
        </div>
      ) : (
        <div className="space-y-4">
          <ul className="divide-y divide-border overflow-hidden rounded-xl border border-border bg-surface">
            {sections.map((section) => (
              <li key={section.key}>
                <button
                  type="button"
                  data-portal-open={section.key}
                  onClick={() => show(section.key)}
                  className="flex min-h-16 w-full items-center gap-3.5 px-4 py-3 text-start transition-colors hover:bg-surface-hover focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-primary"
                >
                  <span className="shrink-0 text-fg-muted [&_svg]:size-5" aria-hidden>
                    {section.icon}
                  </span>
                  <span className="min-w-0 flex-1 [overflow-wrap:anywhere]">
                    <span className="block text-sm font-medium text-fg">{section.label}</span>
                    {section.value ? (
                      <span className="block text-sm text-fg-muted">{section.value}</span>
                    ) : null}
                  </span>
                  <ChevronRight
                    size={16}
                    aria-hidden
                    className="shrink-0 text-fg-subtle rtl:rotate-180"
                  />
                </button>
              </li>
            ))}
          </ul>
          {foot}
        </div>
      )}
    </div>
  );
}
