import { t } from "../../i18n";
import { api, ApiError, apiFetch } from "../../lib/api";
import type { EtherUser } from "../../lib/types";

/**
 * A viewer's settings as a template: stream limit, rating limit, allowed
 * libraries, parental controls, audio and subtitle choices and Live TV
 * access. Identity, sign-in methods, history and taste are not part of it.
 */
export type ViewerSettingsTemplate = {
  user: Pick<EtherUser, "streamLimit" | "maxContentRating" | "allowedLibraries">;
  safetyPolicy: unknown;
  streamPrefs: unknown;
  liveTVPolicy: unknown;
};

/** Reads a viewer's settings once, so they can be written onto many viewers. */
export async function readViewerSettings(id: number): Promise<ViewerSettingsTemplate> {
  const [users, safetyPolicy, streamPrefs, liveTVPolicy] = await Promise.all([
    api.users(),
    apiFetch<unknown>(`/safety/policies/${id}`),
    apiFetch<unknown>(`/stream-preferences/${id}`),
    apiFetch<unknown>(`/livetv/policies/${id}`).catch((err: unknown) => {
      if (err instanceof ApiError && err.status === 404) return null;
      throw err;
    }),
  ]);
  const template = users.find((u) => u.id === id);
  if (!template) throw new Error(t("That viewer no longer exists."));
  return {
    user: {
      streamLimit: template.streamLimit,
      maxContentRating: template.maxContentRating,
      allowedLibraries: template.allowedLibraries ?? [],
    },
    safetyPolicy,
    streamPrefs,
    liveTVPolicy,
  };
}

/** Replaces a viewer's settings with the template's. */
export async function writeViewerSettings(id: number, template: ViewerSettingsTemplate) {
  await api.updateUser(id, template.user);
  await apiFetch(`/safety/policies/${id}`, {
    method: "PUT",
    body: JSON.stringify(template.safetyPolicy),
  });
  await apiFetch(`/stream-preferences/${id}`, {
    method: "PUT",
    body: JSON.stringify(template.streamPrefs),
  });
  if (template.liveTVPolicy !== null) {
    await apiFetch(`/livetv/policies/${id}`, {
      method: "PUT",
      body: JSON.stringify(template.liveTVPolicy),
    });
  }
}
