import { cn } from "@braedonsaunders/appkit-ui";

/**
 * A filter chip that reads as a button on every theme: an outlined pill,
 * filled with the primary colour when it is on.
 */
export function filterChipClass(pressed: boolean): string {
  return cn(
    "cursor-pointer rounded-full border px-3",
    pressed
      ? "border-primary bg-primary-subtle text-primary hover:bg-primary-subtle hover:text-primary"
      : "border-border bg-surface text-fg-muted hover:border-fg-subtle hover:bg-surface-hover hover:text-fg",
  );
}
