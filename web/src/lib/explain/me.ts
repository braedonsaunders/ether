import { t } from "../../i18n";
import type { Explain } from "./index";
/**
 * A viewer's own choices, shown in the owner's console. Every row edits that person's account: object
 * fields, a key and a summary, no tier, no index row, no config path.
 */
export const entries: Record<string, Explain> = {
  "me-favourite-episode-alerts": {
    get label() {
      return t("New episodes from favourite shows");
    },
    get summary() {
      return t("Alerts the viewer when a show they favourited has a new episode.");
    },
    get what() {
      return t(
        "Ether looks at the shows this viewer has favourited and sends them an alert when a new episode airs. Turning it on starts a fresh baseline: episodes that already aired are not announced. Only episodes of currently favourited, visible shows count.",
      );
    },
    get impact() {
      return t("A small scan on a regular schedule. Alerts go to this viewer only.");
    },
    get bestFor() {
      return t("A viewer who follows weekly shows.");
    },
  },
  "me-favourites-playlist": {
    get label() {
      return t("Favourites playlist in Plex");
    },
    get summary() {
      return t("Shows the viewer's favourites as a playlist in Plex.");
    },
    get what() {
      return t(
        "Ether shows the viewer's favourite titles as a marked playlist named Favorites in Plex. The playlist is built from the viewer's favourites each time, so adding or removing a favourite changes it; no second list is kept.",
      );
    },
    get bestFor() {
      return t("Viewers who use Plex apps that show playlists but not favourites.");
    },
  },
};
