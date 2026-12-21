import type { ReactNode } from "react";
import { t } from "../i18n";

/** A title name that opens the title in the console's chosen web player (Vela or Jellyfin web).
 *  It never opens the row it sits in. */
export function TitleLink({
  onOpen,
  disabled,
  className,
  children,
}: {
  onOpen?: () => void;
  disabled: boolean;
  className?: string;
  children: ReactNode;
}) {
  if (!onOpen) return <span className={className}>{children}</span>;
  return (
    <button
      type="button"
      data-title-link
      title={t("Open the web player")}
      disabled={disabled}
      className={`${className ?? ""} cursor-pointer text-left hover:underline focus-visible:underline focus-visible:outline-none`}
      onClick={(e) => {
        e.stopPropagation();
        onOpen();
      }}
    >
      {children}
    </button>
  );
}

/** A poster that opens its title in the console's chosen web player. */
export function PosterLink({
  onOpen,
  disabled,
  children,
}: {
  onOpen?: () => void;
  disabled: boolean;
  children: ReactNode;
}) {
  if (!onOpen) return <>{children}</>;
  return (
    <button
      type="button"
      data-title-link
      title={t("Open the web player")}
      aria-label={t("Open the web player")}
      disabled={disabled}
      className="shrink-0 cursor-pointer rounded-md transition-opacity hover:opacity-80 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
      onClick={(e) => {
        e.stopPropagation();
        onOpen();
      }}
    >
      {children}
    </button>
  );
}
