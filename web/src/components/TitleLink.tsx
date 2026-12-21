import type { ReactNode } from "react";
import { t } from "../i18n";
import { openTitleInWebPlayer } from "../lib/webPlayer";

/** A title name that opens the title in the console's chosen web player (Vela or Jellyfin web).
 *  Without a rating key it is plain text. It never opens the row it sits in. */
export function TitleLink({
  ratingKey,
  className,
  children,
}: {
  ratingKey?: number | null;
  className?: string;
  children: ReactNode;
}) {
  if (!ratingKey || ratingKey <= 0) return <span className={className}>{children}</span>;
  return (
    <button
      type="button"
      data-title-link
      title={t("Open the web player")}
      className={`${className ?? ""} cursor-pointer text-left hover:underline focus-visible:underline focus-visible:outline-none`}
      onClick={(e) => {
        e.stopPropagation();
        void openTitleInWebPlayer(ratingKey);
      }}
    >
      {children}
    </button>
  );
}

/** A poster that opens its title in the console's chosen web player; plain without a key. */
export function PosterLink({
  ratingKey,
  children,
}: {
  ratingKey?: number | null;
  children: ReactNode;
}) {
  if (!ratingKey || ratingKey <= 0) return <>{children}</>;
  return (
    <button
      type="button"
      data-title-link
      title={t("Open the web player")}
      aria-label={t("Open the web player")}
      className="shrink-0 cursor-pointer rounded-md transition-opacity hover:opacity-80 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
      onClick={(e) => {
        e.stopPropagation();
        void openTitleInWebPlayer(ratingKey);
      }}
    >
      {children}
    </button>
  );
}
