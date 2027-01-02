import { msg } from "../../i18n";
import type { Explain } from "./index";

/**
 * Libraries pages. Every row here edits one library, so these are object
 * fields: a key and a summary, no tier, no index row (stage B).
 */
export const entries: Record<string, Explain> = {
  "library-card-shape": {
    label: msg("Card shape"),
    summary: msg("The shape of this library's poster cards in apps."),
    what: msg(
      "Sets whether titles in this library show as posters, wide cards or squares in apps. A plugin library can also follow the plugin's own choice.",
    ),
    default: msg("Poster; plugin libraries follow the plugin."),
  },
  "library-plugin-setup": {
    label: msg("Plugin setup"),
    summary: msg("Finish the plugin's setup before this library can be used."),
    what: msg(
      "The plugin behind this library needs its setup finished first. Until then the library stays hidden in apps. The button opens the plugin's setup page.",
    ),
  },
  "library-kind": {
    label: msg("Kind"),
    summary: msg("The kind of media this library holds."),
    what: msg(
      "Shows what the library holds, such as Movies, TV shows, or a plugin's kind. It is read only.",
    ),
  },
  "library-own-app-only": {
    label: msg("Only in its own app"),
    summary: msg("The plugin serves this library itself instead of through the apps listed above."),
    what: msg(
      "Stops Ether from showing this library in Plex, Jellyfin and the other apps. Only the plugin's own app serves it, through the switches listed below.",
    ),
    avoidWhen: msg("You want the library to appear in your normal apps."),
  },
  "library-collection-source": {
    label: msg("Collection"),
    summary: msg("The collection this library is built from."),
    what: msg(
      "This library shows titles from one collection. Open the source row to choose a different collection.",
    ),
  },
  "library-details-from": {
    label: msg("Details from"),
    summary: msg("Where this library gets titles' details and artwork."),
    what: msg(
      "Picks which metadata service gives titles in this library their details and artwork. Automatic uses the first configured service that supports the library's type. A service that is not set up does not appear.",
    ),
    default: msg("Automatic."),
  },
  "library-name": {
    label: msg("Name"),
    summary: msg("The name this library shows in the console and apps."),
    what: msg("Renames the library everywhere it shows. The name cannot be empty."),
  },
  "library-hide-from-apps": {
    label: msg("Hide from apps"),
    summary: msg("The library stays in this console but disappears from every app."),
    what: msg(
      "Removes the library from every app while keeping it in this console. Titles, watch history and settings are untouched.",
    ),
    default: msg("Off."),
  },
  "library-sharing": {
    label: msg("Sharing"),
    summary: msg("Who can see this library, set per viewer under Viewers."),
    what: msg("Who can see a library is set for each viewer, not here. The button opens Viewers."),
  },
  "library-delete": {
    label: msg("Delete this library"),
    summary: msg("Removes the library; media and watch history are kept."),
    what: msg(
      "Takes the library out of the console and the apps. Media, the titles it held and watch history are kept; only the library's own definition is removed.",
    ),
    avoidWhen: msg("You only want to stop showing it: use Hide from apps."),
  },
  "library-sync": {
    label: msg("Library sync"),
    summary: msg("Shows and runs this library's sync with its source."),
    what: msg(
      "Shows the last sync of a plugin library with its plugin and lets you run one. If a sync would remove titles, Ether asks whether to keep the existing ones or remove those now missing.",
    ),
  },
};
