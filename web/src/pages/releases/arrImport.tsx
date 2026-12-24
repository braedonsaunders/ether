import {
  Alert,
  AlertDescription,
  AlertTitle,
  Button,
  SettingsSection,
} from "@braedonsaunders/appkit-ui";
import { RefreshCw } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { LoadingInline } from "../../components/feedback";
import { t, tn } from "../../i18n";
import { errorMessage, isAbort } from "../../lib/api";
import { formatNumber } from "../../lib/format";
import { useAsync } from "../../lib/hooks";
import { releaseConsole, type ArrImportPreview } from "../../lib/releases";
import { PickList } from "./PickList";

/** What an import from a Radarr or Sonarr connection has chosen and previewed. */
export function useArrImport(active: boolean) {
  const [chosen, setChosen] = useState("");
  const [picked, setPicked] = useState<string[]>([]);
  const [previews, setPreviews] = useState<ArrImportPreview[] | null>(null);
  const [previewing, setPreviewing] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [names, setNames] = useState<Record<string, string>>({});
  const [nameErrors, setNameErrors] = useState<Record<string, string>>({});
  const request = useRef<AbortController | null>(null);

  const connections = useAsync(
    (signal) => (active ? releaseConsole.arrConnections(signal) : Promise.resolve([])),
    [active],
  );
  const connection = chosen || connections.data?.[0]?.id || "";
  const profiles = useAsync(
    (signal) =>
      active && connection
        ? releaseConsole.arrProfiles(connection, signal)
        : Promise.resolve({ items: [] }),
    [active, connection],
    connection,
  );

  function clear() {
    request.current?.abort();
    setPreviews(null);
    setPreviewing(false);
    setError(null);
    setNames({});
    setNameErrors({});
  }

  useEffect(() => {
    if (active) return;
    clear();
    setChosen("");
    setPicked([]);
  }, [active]);

  const ready = (previews ?? []).filter((p) => p.plan && !p.plan.unusable);
  return {
    connections,
    connection,
    profiles,
    picked,
    previews,
    previewing,
    error,
    names,
    nameErrors,
    ready: ready.length > 0 && !previewing,
    choose(id: string) {
      clear();
      setPicked([]);
      setChosen(id);
    },
    toggle(id: string) {
      clear();
      setPicked((now) => (now.includes(id) ? now.filter((p) => p !== id) : [...now, id]));
    },
    rename(id: string, name: string) {
      setNames((now) => ({ ...now, [id]: name }));
      setNameErrors({});
    },
    async preview() {
      clear();
      const ctl = new AbortController();
      request.current = ctl;
      setPreviewing(true);
      try {
        const items = await releaseConsole.previewArrImport(connection, picked, ctl.signal);
        if (ctl.signal.aborted) return;
        setPreviews(items);
        setNames(Object.fromEntries(items.map((p) => [p.id, p.plan?.profile.name ?? ""])));
      } catch (e) {
        if (!isAbort(e) && !ctl.signal.aborted) setError(e);
      } finally {
        if (request.current === ctl) setPreviewing(false);
      }
    },
    /** Adds what can be added; null when a name has to be changed first. */
    async save(taken: string[]): Promise<string[] | null> {
      const used = new Set(taken);
      const errors: Record<string, string> = {};
      const chosenNames = ready.map(({ id }) => ({ id, name: (names[id] ?? "").trim() }));
      for (const { id, name } of chosenNames) {
        if (!name) errors[id] = t("Enter a name.");
        else if (used.has(name))
          errors[id] = t('A profile named "{name}" already exists; choose another name.', { name });
        used.add(name);
      }
      setNameErrors(errors);
      if (Object.keys(errors).length) return null;
      return (await releaseConsole.importArrProfiles(connection, chosenNames)).names;
    },
  };
}

/** The connection and its profiles to choose from. */
export function ArrProfilePicker({ arr }: { arr: ReturnType<typeof useArrImport> }) {
  const { connections, profiles } = arr;
  const list = profiles.data?.items ?? [];
  const failed = connections.error ? connections : profiles.error ? profiles : null;
  return (
    <SettingsSection title={t("From Sonarr or Radarr")}>
      <div className="space-y-4 px-4 py-3 sm:px-5">
        {connections.data?.length ? (
          <div className="space-y-2">
            <p className="text-sm font-medium text-fg">{t("Connection")}</p>
            <PickList
              label={t("Connection")}
              items={connections.data.map((c) => ({
                id: c.id,
                name: c.name,
                hint: c.app === "sonarr" ? "Sonarr" : "Radarr",
              }))}
              value={arr.connection}
              onPick={arr.choose}
            />
          </div>
        ) : null}
        {failed ? (
          <div className="space-y-2">
            <p className="text-xs text-danger">{errorMessage(failed.error)}</p>
            <Button variant="outline" size="sm" onClick={() => void failed.reload()}>
              <RefreshCw size={14} /> {t("Try again")}
            </Button>
          </div>
        ) : connections.loading || profiles.loading || !connections.data ? (
          <LoadingInline label={t("Loading profiles…")} />
        ) : !connections.data.length ? (
          <p className="text-sm text-fg-muted">
            {t("No Sonarr or Radarr is connected. Connect one under Integrations first.")}
          </p>
        ) : !list.length ? (
          <p className="text-sm text-fg-muted">{t("This connection has no quality profiles.")}</p>
        ) : (
          <div className="space-y-2">
            <p className="text-sm font-medium text-fg">{t("Quality profiles")}</p>
            <PickList
              label={t("Quality profiles")}
              items={list.map((p) => ({
                id: p.id,
                name: p.name,
                hint: tn(p.formats, "{count} custom format", "{count} custom formats", {
                  count: formatNumber(p.formats),
                }),
              }))}
              value={arr.picked}
              onPick={arr.toggle}
            />
            <Button
              size="sm"
              variant="outline"
              disabled={!arr.picked.length || arr.previewing}
              onClick={() => void arr.preview()}
            >
              {t("Preview")}
            </Button>
          </div>
        )}
        {arr.error ? (
          <Alert variant="destructive" role="alert">
            <AlertTitle>{t("Couldn't read that profile")}</AlertTitle>
            <AlertDescription>{errorMessage(arr.error)}</AlertDescription>
          </Alert>
        ) : null}
      </div>
    </SettingsSection>
  );
}
