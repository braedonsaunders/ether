import type { ReactNode } from "react";

/** One connected account: its mark, whose it is, and one button. */
export function AccountRow({
  mark,
  name,
  detail,
  action,
  children,
}: {
  mark?: ReactNode;
  name: string;
  detail: string;
  action?: ReactNode;
  children?: ReactNode;
}) {
  return (
    <div className="space-y-3 px-5 py-3.5">
      <div className="flex min-h-10 flex-wrap items-center gap-3">
        {mark ? (
          <span aria-hidden className="shrink-0 text-fg">
            {mark}
          </span>
        ) : null}
        <div className="min-w-0 flex-[1_1_8rem] [overflow-wrap:anywhere]">
          <h3 className="text-sm font-medium text-fg">{name}</h3>
          <p className="text-sm text-fg-muted">{detail}</p>
        </div>
        {action}
      </div>
      {children}
    </div>
  );
}
