import { Badge, cn } from "@braedonsaunders/appkit-ui";
import { AlertTriangle, XCircle } from "lucide-react";
import { t } from "../../i18n";
import type { Channel } from "./model";

/** Says that neither the channel nor a backup of it works. A sign and words
 * carry it; the colour only repeats them. */
export function ChannelFailing({
  value,
  short,
}: {
  value?: Channel["failing"];
  /** For the guide's narrow channel column: fewer words, cut off where it ends. */
  short?: boolean;
}) {
  if (!value) return null;
  const day = value === "for_a_day";
  const Sign = day ? XCircle : AlertTriangle;
  const label = day ? t("Down over a day") : t("Failed recently");
  const words = !short ? label : day ? t("Still down") : t("Failed");
  return (
    <Badge
      variant={day ? "destructive" : "warning"}
      // Flat: under a channel's name it has to fit inside the guide's row.
      className={cn(
        "h-4 gap-0.5 whitespace-nowrap px-1.5 py-0 text-[10px] leading-none",
        short ? "min-w-0 max-w-full" : "shrink-0",
      )}
      title={label}
    >
      <Sign size={10} className="shrink-0" aria-hidden />
      <span className="truncate">{words}</span>
    </Badge>
  );
}
