import {
  Alert,
  AlertDescription,
  Button,
  Input,
  Label,
  SettingsSection,
  confirmDialog,
  toast,
} from "@braedonsaunders/appkit-ui";
import { useCallback, useEffect, useId, useState, type FormEvent } from "react";
import { PasswordInput } from "../../components/fields";
import { SettingsRow } from "../../components/SettingsRow";
import { t, tn } from "../../i18n";
import { relativeTime } from "../../lib/format";

// "My Live TV source" on /ether/me: one M3U playlist (and optional XMLTV
// guide) a viewer adds for themselves when the server owner allows it. Its
// channels show up only for this viewer, in every app. Served by
// /api/me/livetv/source; the server refuses Kids accounts and viewers with
// Live TV switched off, and answers `available: false` for them.

type ViewerSource = {
  id: string;
  name: string;
  playlistUrl: string;
  guideUrl?: string;
  username?: string;
  hasPassword?: boolean;
  paused?: boolean;
  channelCount: number;
  cappedChannels?: number;
  maxChannels: number;
  updatedAt?: string;
  lastError?: string;
};

type Reply = { available: boolean; maxChannels: number; source: ViewerSource | null };

type Draft = {
  name: string;
  playlistUrl: string;
  guideUrl: string;
  username: string;
  password: string;
};

async function call<T>(
  token: string,
  path: string,
  method?: "PUT" | "POST" | "DELETE",
  body?: unknown,
) {
  const res = await fetch(`/ether/api/me/livetv/source${path}`, {
    method: method ?? "GET",
    headers: {
      Authorization: `Bearer ${token}`,
      // Every change carries the CSRF header and a JSON type, body or not.
      ...(method ? { "Content-Type": "application/json", "X-Ether-Request": "1" } : {}),
    },
    ...(body === undefined ? {} : { body: JSON.stringify(body) }),
  });
  const text = await res.text();
  const data = text ? (JSON.parse(text) as { error?: { message?: string } }) : null;
  if (!res.ok) {
    throw new Error(data?.error?.message || t("The request could not be completed. Try again."));
  }
  return data as T;
}

const errorText = (e: unknown) =>
  e instanceof Error ? e.message : t("The request could not be completed. Try again.");

function toDraft(source: ViewerSource | null): Draft {
  return {
    name: source?.name ?? "",
    playlistUrl: source?.playlistUrl ?? "",
    guideUrl: source?.guideUrl ?? "",
    username: source?.username ?? "",
    password: "",
  };
}

export function MyLiveTVSource({ token }: { token: string }) {
  const [reply, setReply] = useState<Reply | null>(null);
  const [draft, setDraft] = useState<Draft | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const formId = useId();

  const load = useCallback(async () => {
    try {
      setReply(await call<Reply>(token, ""));
    } catch {
      // Keep the page clean when Live TV can't answer.
      setReply(null);
    }
  }, [token]);

  useEffect(() => {
    void load();
  }, [load]);

  if (!reply || (!reply.available && !reply.source)) return null;
  const source = reply.source;

  const save = async (e: FormEvent) => {
    e.preventDefault();
    if (!draft || busy) return;
    setBusy(true);
    setError("");
    try {
      setReply(await call<Reply>(token, "", "PUT", draft));
      setDraft(null);
      toast.success(t("Source saved"));
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  };

  const refresh = async () => {
    setBusy(true);
    setError("");
    try {
      setReply(await call<Reply>(token, "/refresh", "POST"));
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  };

  const remove = async () => {
    if (
      !(await confirmDialog({
        title: t("Remove your Live TV source?"),
        message: t("Its channels leave all your apps."),
        confirmLabel: t("Remove"),
        tone: "danger",
      }))
    )
      return;
    setBusy(true);
    setError("");
    try {
      setReply(await call<Reply>(token, "", "DELETE"));
      setDraft(null);
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  };

  const set = (patch: Partial<Draft>) => setDraft((d) => (d ? { ...d, ...patch } : d));

  return (
    <SettingsSection>
      <SettingsRow
        className="max-sm:flex-row max-sm:items-center"
        title={<h2 className="font-semibold">{t("My Live TV source")}</h2>}
        description={
          source
            ? `${source.name} · ${tn(source.channelCount, "{count} channel", "{count} channels")}`
            : t("Add an M3U playlist of live channels. Only you see them, in all your apps.")
        }
        control={
          draft ? null : source ? (
            <div className="flex flex-wrap gap-2">
              {reply.available && !source.paused ? (
                <>
                  <Button variant="outline" disabled={busy} onClick={() => void refresh()}>
                    {t("Refresh")}
                  </Button>
                  <Button
                    variant="outline"
                    disabled={busy}
                    onClick={() => setDraft(toDraft(source))}
                  >
                    {t("Edit")}
                  </Button>
                </>
              ) : null}
              <Button variant="outline" disabled={busy} onClick={() => void remove()}>
                {t("Remove")}
              </Button>
            </div>
          ) : (
            <Button disabled={busy} onClick={() => setDraft(toDraft(null))}>
              {t("Add source")}
            </Button>
          )
        }
      />

      {source && !draft ? (
        <div className="space-y-1 px-5 pb-4 text-sm text-fg-muted">
          {!reply.available ? (
            <p>{t("The server owner turned this off. You can still remove your source.")}</p>
          ) : source.paused ? (
            <p>{t("The server owner paused your source.")}</p>
          ) : null}
          {source.cappedChannels ? (
            <p>{t("Only the first {max} channels are kept.", { max: source.maxChannels })}</p>
          ) : null}
          {source.updatedAt ? (
            <p>{t("refreshed {when}", { when: relativeTime(source.updatedAt) })}</p>
          ) : null}
          {source.lastError ? (
            <p className="text-danger">
              {t("Last refresh failed")}: {source.lastError}
            </p>
          ) : null}
        </div>
      ) : null}

      {draft ? (
        <form id={formId} onSubmit={(e) => void save(e)} className="space-y-3 px-5 py-4">
          <div className="space-y-1.5">
            <Label htmlFor={`${formId}-name`}>{t("Name")}</Label>
            <Input
              id={`${formId}-name`}
              required
              maxLength={100}
              value={draft.name}
              disabled={busy}
              onChange={(e) => set({ name: e.currentTarget.value })}
            />
          </div>
          <div className="space-y-1.5">
            <Label htmlFor={`${formId}-playlist`}>{t("Playlist web address")}</Label>
            <Input
              id={`${formId}-playlist`}
              required
              type="url"
              placeholder="https://"
              value={draft.playlistUrl}
              disabled={busy}
              onChange={(e) => set({ playlistUrl: e.currentTarget.value })}
            />
          </div>
          <div className="space-y-1.5">
            <Label htmlFor={`${formId}-guide`}>{t("Guide web address (optional)")}</Label>
            <Input
              id={`${formId}-guide`}
              type="url"
              placeholder="https://"
              value={draft.guideUrl}
              disabled={busy}
              onChange={(e) => set({ guideUrl: e.currentTarget.value })}
            />
          </div>
          <div className="grid gap-3 sm:grid-cols-2">
            <div className="space-y-1.5">
              <Label htmlFor={`${formId}-username`}>{t("Username")}</Label>
              <Input
                id={`${formId}-username`}
                autoComplete="off"
                value={draft.username}
                disabled={busy}
                onChange={(e) => set({ username: e.currentTarget.value })}
              />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor={`${formId}-password`}>{t("Password")}</Label>
              <PasswordInput
                id={`${formId}-password`}
                autoComplete="new-password"
                value={draft.password}
                disabled={busy}
                onChange={(e) => set({ password: e.currentTarget.value })}
              />
            </div>
          </div>
          {source?.hasPassword ? (
            <p className="text-sm text-fg-muted">
              {t("Leave the password empty to keep the saved one.")}
            </p>
          ) : null}
          {busy ? (
            <p className="text-sm text-fg-muted" role="status">
              {t("Loading your playlist. This can take a minute.")}
            </p>
          ) : null}
          <div className="flex flex-wrap gap-2">
            <Button type="submit" disabled={busy}>
              {busy ? t("Saving…") : t("Save")}
            </Button>
            <Button
              type="button"
              variant="outline"
              disabled={busy}
              onClick={() => {
                setDraft(null);
                setError("");
              }}
            >
              {t("Cancel")}
            </Button>
          </div>
        </form>
      ) : null}

      {error ? (
        <div className="px-5 py-3">
          <Alert variant="destructive" role="alert">
            <AlertDescription>{error}</AlertDescription>
          </Alert>
        </div>
      ) : null}
    </SettingsSection>
  );
}
