import { t, tc } from "../../i18n";

type Medium = "video" | "audio" | "book" | "photo" | "unknown";

export function activityMedium(
  item: { mediaClass?: string; pluginItem?: boolean },
  liveTV = false,
): Medium {
  if (liveTV) return "video";
  switch (item.mediaClass) {
    case "music":
    case "audiobook":
    case "podcast":
      return "audio";
    case "book":
      return "book";
    case "photo":
      return "photo";
    case "video":
      return "video";
    default:
      return item.pluginItem ? "unknown" : "video";
  }
}

export function hasPlaybackFigures(medium: Medium) {
  return medium !== "book" && medium !== "photo";
}

/** A film always shows its playback figures; anything else only those it really has. */
export function showsFigure(medium: Medium, value: unknown) {
  return hasPlaybackFigures(medium) && (medium === "video" || Boolean(value));
}

/** How a play is delivered says nothing about a kind Ether doesn't know, until it is converted. */
export function showsDelivery(medium: Medium, converting: unknown) {
  return hasPlaybackFigures(medium) && (medium !== "unknown" || Boolean(converting));
}

/** One heading for everything in use: the exact words while all of it is the same kind. */
export function activityNowAll(mediums: Medium[]) {
  const kinds = new Set(mediums);
  if (kinds.size > 1) return t("In use");
  return activityNow([...kinds][0] ?? "video");
}

export function activityNow(medium: Medium) {
  switch (medium) {
    case "audio":
      return t("Listening now");
    case "book":
      return t("Reading now");
    case "photo":
      return t("Viewing now");
    case "unknown":
      return t("In use");
    default:
      return t("Streaming now");
  }
}

export function activityCompleted(medium: Medium) {
  switch (medium) {
    case "audio":
      return t("Listened");
    case "book":
      return tc("activity history status", "Read");
    case "photo":
      return t("Viewed");
    default:
      return t("Completed");
  }
}

export function historyDevice(play: {
  device: string;
  platform: string;
  pluginName?: string;
  clientProtocol?: string;
}) {
  const label = play.device || play.platform;
  if (
    play.pluginName &&
    (!label || `plugin:${label}` === play.clientProtocol || label === play.clientProtocol)
  ) {
    return play.pluginName;
  }
  return label;
}
