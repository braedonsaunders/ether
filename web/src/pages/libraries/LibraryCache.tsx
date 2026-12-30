import { Button, SettingsSection, Spinner, toast } from "@braedonsaunders/appkit-ui";
import { useId, useMemo, useState, type ReactNode } from "react";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel } from "../../components/feedback";
import { NumberInput } from "../../components/fields";
import { useDraft } from "../../components/SaveBar";
import { SettingsRow } from "../../components/SettingsRow";
import { t, tn } from "../../i18n";
import { errorMessage } from "../../lib/api";
import { formatBytes } from "../../lib/format";
import { useAsync } from "../../lib/hooks";
import { librariesApi, type Library, type LibraryCache } from "./api";

const GIB = 1024 ** 3;

/** Quota and TTL are keyed by library ID, so these stay with the library. */
export function LibraryCacheCard({
  library,
  data,
  maxBytes,
  ttlSeconds,
  onChange,
  onReload,
}: {
  library: Pick<Library, "id" | "name">;
  data: LibraryCache;
  maxBytes: number;
  ttlSeconds: number;
  onChange: (bytes: number, seconds: number) => void;
  onReload: () => void;
}) {
  const [busy, setBusy] = useState(false);
  const keepId = useId();
  const forgetId = useId();
  const run = async (purge: boolean) => {
    if (
      purge &&
      !window.confirm(t("Delete every downloaded file for {name}?", { name: library.name }))
    )
      return;
    setBusy(true);
    try {
      await (purge ? librariesApi.purgeCache(library.id) : librariesApi.sweepCache(library.id));
      onReload();
      toast.success(t("Old files cleared"));
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <SettingsSection title={t("Downloaded files")}>
      <SettingsRow
        setting="library-cache-space-used"
        title={t("Space used")}
        description={tn(
          data.blobs,
          "{count} file kept for quick opening",
          "{count} files kept for quick opening",
        )}
        control={
          <span className="text-sm font-medium tabular-nums text-fg">{formatBytes(data.used)}</span>
        }
      />
      <SettingsRow
        setting="library-cache-keep-at-most"
        title={<label htmlFor={keepId}>{t("Keep at most")}</label>}
        description={t(
          "Zero uses the plugin’s default limit, or the media budget if the plugin sets none.",
        )}
        control={
          <span className="flex items-center gap-2">
            <NumberInput
              id={keepId}
              aria-label={t("Keep at most")}
              className="w-28"
              min={0}
              step={0.5}
              value={Math.round((maxBytes / GIB) * 100) / 100}
              onChange={(n) => onChange(Math.round(Math.max(0, n) * GIB), ttlSeconds)}
            />
            <span className="text-sm text-fg-muted">GiB</span>
          </span>
        }
      />
      <SettingsRow
        setting="library-cache-forget-after"
        title={<label htmlFor={forgetId}>{t("Forget files after")}</label>}
        description={t(
          "Days before unused files are removed. Zero keeps files until space is needed.",
        )}
        control={
          <span className="flex items-center gap-2">
            <NumberInput
              id={forgetId}
              aria-label={t("Forget files after")}
              className="w-28"
              min={0}
              step={1}
              value={Math.round((ttlSeconds / 86400) * 100) / 100}
              onChange={(n) => onChange(maxBytes, Math.round(Math.max(0, n) * 86400))}
            />
            <span className="text-sm text-fg-muted">{t("days")}</span>
          </span>
        }
      />
      <SettingsRow
        setting="library-cache-cached-files"
        title={t("Cached files")}
        control={
          <div className="flex flex-wrap gap-2">
            <Button size="sm" variant="outline" disabled={busy} onClick={() => void run(false)}>
              {t("Clear old files")}
            </Button>
            <Button size="sm" variant="ghost" disabled={busy} onClick={() => void run(true)}>
              {t("Delete all files")}
            </Button>
          </div>
        }
      />
    </SettingsSection>
  );
}

/** Keeps a row's size beside its name on phones. */
const BESIDE = "max-sm:flex-row max-sm:items-center";

/** Every library in one list, with the space its titles take now. */
export function LibraryCaches({ onEditBudget }: { onEditBudget?: () => void }) {
  const usage = useAsync((signal) => librariesApi.cacheUse(signal), []);
  const [editing, setEditing] = useState<Pick<Library, "id" | "name"> | null>(null);
  if (usage.error) return <ErrorPanel error={usage.error} onRetry={() => void usage.reload()} />;
  if (!usage.data)
    return (
      <div className="py-10 text-center">
        <Spinner size={20} label={t("Loading library caches")} />
      </div>
    );
  const { used, budget, other, reading, libraries } = usage.data;
  return (
    <>
      <SettingsSection title={t("Space used")}>
        <SettingsRow
          setting="library-cache-total"
          title={t("All libraries")}
          description={
            reading
              ? t("Still reading the drive. The numbers can be too low.")
              : budget > 0
                ? t("They share this budget. A title in two libraries counts once here.")
                : t("A title in two libraries counts once here.")
          }
          control={
            <span className="flex items-center gap-3">
              <Size>
                {budget > 0
                  ? t("{used} of {budget}", {
                      used: formatBytes(used),
                      budget: formatBytes(budget),
                    })
                  : formatBytes(used)}
              </Size>
              {onEditBudget ? (
                <Button size="sm" variant="outline" onClick={onEditBudget}>
                  {t("Change budget")}
                </Button>
              ) : null}
            </span>
          }
        />
        {libraries.map((library) => (
          <SettingsRow
            key={library.id}
            setting={`library-cache-${library.id}`}
            className={BESIDE}
            title={library.name}
            description={limitText(library.files)}
            control={
              <span className="flex items-center gap-3">
                <Size>{formatBytes(library.used)}</Size>
                {library.files ? (
                  <Button
                    size="sm"
                    variant="outline"
                    aria-label={t("Limits for {name}", { name: library.name })}
                    onClick={() => setEditing(library)}
                  >
                    {t("Limits")}
                  </Button>
                ) : null}
              </span>
            }
          />
        ))}
        {other > 0 ? (
          <SettingsRow
            setting="library-cache-other"
            className={BESIDE}
            title={t("Not in a library")}
            description={t("Prepared downloads and titles that are in no library.")}
            control={<Size>{formatBytes(other)}</Size>}
          />
        ) : null}
      </SettingsSection>
      {editing ? (
        <LibraryLimits
          key={editing.id}
          library={editing}
          onChanged={() => void usage.reload()}
          onClose={() => setEditing(null)}
        />
      ) : null}
    </>
  );
}

function Size({ children }: { children: ReactNode }) {
  return <span className="text-sm font-medium tabular-nums text-fg">{children}</span>;
}

/** What a plugin library keeps, when it has limits of its own. */
function limitText(files?: { maxBytes: number; ttlSeconds: number }) {
  if (!files) return undefined;
  const days = Math.round((files.ttlSeconds / 86400) * 100) / 100;
  return (
    [
      files.maxBytes > 0 && t("Keeps at most {size}.", { size: formatBytes(files.maxBytes) }),
      days > 0 && tn(days, "Forgets files after {count} day.", "Forgets files after {count} days."),
    ]
      .filter(Boolean)
      .join(" ") || undefined
  );
}

function LibraryLimits({
  library,
  onChanged,
  onClose,
}: {
  library: Pick<Library, "id" | "name">;
  onChanged: () => void;
  onClose: () => void;
}) {
  const cache = useAsync((signal) => librariesApi.cache(library.id, signal), [library.id]);
  const saved = useMemo(
    () =>
      cache.data ? { maxBytes: cache.data.maxBytes, ttlSeconds: cache.data.ttlSeconds } : null,
    [cache.data],
  );
  const { draft, setDraft, dirty } = useDraft(saved);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>(null);

  async function save() {
    if (!draft) return;
    setSaving(true);
    setError(null);
    try {
      await librariesApi.setCache(library.id, draft.maxBytes, draft.ttlSeconds);
      toast.success(t("Settings saved"), { description: library.name });
      onChanged();
      onClose();
    } catch (e) {
      setError(e);
      setSaving(false);
    }
  }

  return (
    <Drawer
      open
      onClose={onClose}
      title={library.name}
      footer={
        <div className="flex items-center justify-end">
          <Button onClick={() => void save()} disabled={!dirty || saving}>
            {saving ? t("Saving…") : t("Save changes")}
          </Button>
        </div>
      }
    >
      <div className="space-y-4">
        {cache.error ? (
          <ErrorPanel error={cache.error} onRetry={() => void cache.reload()} />
        ) : null}
        {error ? <ErrorPanel error={error} /> : null}
        {cache.data && draft ? (
          <LibraryCacheCard
            library={library}
            data={cache.data}
            maxBytes={draft.maxBytes}
            ttlSeconds={draft.ttlSeconds}
            onChange={(maxBytes, ttlSeconds) => setDraft({ maxBytes, ttlSeconds })}
            onReload={() => {
              void cache.reload();
              onChanged();
            }}
          />
        ) : !cache.error ? (
          <div className="py-10 text-center">
            <Spinner size={20} label={t("Loading library caches")} />
          </div>
        ) : null}
      </div>
    </Drawer>
  );
}
