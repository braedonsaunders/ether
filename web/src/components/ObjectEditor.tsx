import type { ReactNode } from "react";
import { ChevronDown, Eye, EyeOff, Lock, Unlock } from "lucide-react";
import { t } from "../i18n";

export function snapObjectAxis(
  position: number,
  stops: readonly number[],
  tolerance: number,
  anchors: readonly number[] = [0],
) {
  let nearest: { value: number; guide: number } | undefined;
  let distance = tolerance;
  for (const guide of stops) {
    for (const anchor of anchors) {
      const value = guide - anchor;
      const delta = Math.abs(value - position);
      if (delta < distance) {
        distance = delta;
        nearest = { value, guide };
      }
    }
  }
  return nearest;
}

export function ObjectInspectorSection({
  title,
  children,
  open,
}: {
  title: string;
  children: ReactNode;
  open?: boolean;
}) {
  return (
    <details open={open} className="group/section border-b border-border py-4">
      <summary className="mb-3 flex cursor-pointer list-none items-center justify-between text-[11px] font-semibold uppercase tracking-wider text-fg-muted">
        {title}
        <ChevronDown size={12} className="transition-transform group-open/section:rotate-180" />
      </summary>
      <div className="space-y-3">{children}</div>
    </details>
  );
}

export function ObjectVisibilityActions({
  hidden,
  locked,
  onHide,
  onLock,
}: {
  hidden?: boolean;
  locked?: boolean;
  onHide: () => void;
  onLock: () => void;
}) {
  return (
    <>
      <button
        type="button"
        className="rounded p-1 hover:bg-surface-hover"
        aria-label={hidden ? t("Show layer") : t("Hide layer")}
        onClick={onHide}
      >
        {hidden ? <EyeOff size={12} /> : <Eye size={12} />}
      </button>
      <button
        type="button"
        className="rounded p-1 hover:bg-surface-hover"
        aria-label={locked ? t("Unlock layer") : t("Lock layer")}
        onClick={onLock}
      >
        {locked ? <Lock size={12} /> : <Unlock size={12} />}
      </button>
    </>
  );
}
