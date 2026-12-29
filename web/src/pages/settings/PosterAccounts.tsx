import { IntegrationSetupFooter } from "../../components/IntegrationSetupFooter";
import { Badge, Input, SettingsSection, toast } from "@braedonsaunders/appkit-ui";
import { useEffect, useState, type ReactNode } from "react";
import { Drawer } from "../../components/Drawer";
import { useInlineConfigError } from "../../components/ConfigProblems";
import { MutationError } from "../../components/feedback";
import { Field, SecretInput } from "../../components/fields";
import { IntegrationAppCard } from "../../components/IntegrationAppCard";
import { IntegrationTab } from "../../components/IntegrationTab";
import { IntegrationMark } from "../../components/integration-brands";
import { SaveBar } from "../../components/SaveBar";
import { localized, t } from "../../i18n";
import { api, ApiError, apiFetch, errorMessage } from "../../lib/api";
import { configFieldMessage } from "../../lib/config-fields";
import { useAsync } from "../../lib/hooks";
import type { FieldError, PosterProviderConfig as Posters } from "../../lib/types";
const emptyPoster: Posters = {
  enabled: false,
  source: "tmdb",
  baseUrl: "",
  apiKey: "",
  urlTemplate: "",
  profile: "",
};

interface PosterService {
  id: string;
  name: string;
  description: string;
  /** The field without which this provider has no posters. */
  needs?: "baseUrl" | "apiKey" | "urlTemplate";
  key: boolean;
  template: boolean;
}

export const POSTER_SERVICES = localized((): PosterService[] => [
  {
    id: "postersplus",
    name: "PostersPlus",
    description: t("Alternate posters from your PostersPlus server."),
    needs: "baseUrl",
    key: true,
    template: false,
  },
  {
    id: "xrdb",
    name: "XRDB",
    description: t("Posters from an XRDB server."),
    needs: "baseUrl",
    key: true,
    template: false,
  },
  {
    id: "betterposters",
    name: "BetterPosters",
    description: t("Styled posters from BetterPosters."),
    key: false,
    template: false,
  },
  {
    id: "rpdb",
    name: "RPDB",
    description: t("Rating posters from Rating Poster Database."),
    needs: "apiKey",
    key: true,
    template: false,
  },
  {
    id: "custom",
    name: t("Custom posters"),
    description: t("Posters from a URL template you provide."),
    needs: "urlTemplate",
    key: false,
    template: true,
  },
]);

export function normalizePosters(value?: Posters | null): Posters {
  const p = { ...emptyPoster, ...value };
  if (!p.version)
    return {
      ...emptyPoster,
      version: 1,
      assetFolder: p.assetFolder,
      ownerEnabled: p.ownerEnabled,
      source: p.enabled ? p.source : "tmdb",
      accounts: p.enabled ? { [p.source]: p } : {},
    };
  return {
    ...p,
    accounts: Object.fromEntries(
      Object.entries(p.accounts ?? {}).map(([id, a]) => [id, { ...emptyPoster, ...a, source: id }]),
    ),
  };
}

/** What the server refused of one account: at its fields, and the rest. */
function refusal(error: unknown, id: string) {
  const at: Record<string, string> = {};
  const named: FieldError[] = [];
  const fields = error instanceof ApiError ? (error.fields ?? []) : [];
  for (const problem of fields) {
    const field =
      problem.field.startsWith(`posters.accounts.${id}.`) && problem.field.split(".")[3];
    if (!field) continue;
    at[field] = configFieldMessage(problem);
    named.push(problem);
  }
  return { at, named, rest: named.length > 0 && named.length === fields.length ? null : error };
}
/**
 * Moves the keys of a pasted PostersPlus link out of the readable address: the
 * access key into the key field, the others into the template, which isn't shown.
 * Saving takes the link apart the same way (config.WithPostersPlusLink).
 */
export function hideLinkKeys(value: Posters): Posters {
  const [server = "", ...rest] = value.baseUrl.split("?");
  if (value.source !== "postersplus" || rest.length === 0) return value;
  const kept: string[] = [];
  const keys: string[] = [];
  let apiKey = value.apiKey;
  for (const part of rest.join("?").split("&")) {
    const at = part.indexOf("=");
    const name = (at < 0 ? part : part.slice(0, at)).trim().toLowerCase();
    if (!/key|token|secret|password|auth/.test(name) || part.includes("{")) kept.push(part);
    else if (name !== "access_key") keys.push(part);
    else {
      try {
        apiKey = decodeURIComponent(part.slice(at + 1).replaceAll("+", " ")) || apiKey;
      } catch {
        kept.push(part);
      }
    }
  }
  if (kept.length === rest.join("?").split("&").length) return value;
  return {
    ...value,
    baseUrl: kept.length ? server + "?" + kept.join("&") : server,
    apiKey,
    urlTemplate: keys.length ? keys.join("&") : value.urlTemplate,
  };
}

function PosterAccountForm({
  value,
  refused,
  onChange,
}: {
  value: Posters;
  refused: Record<string, string>;
  onChange: (p: Posters) => void;
}) {
  const service = POSTER_SERVICES.find((s) => s.id === value.source)!;
  return (
    <SettingsSection title={undefined}>
      <div className="space-y-4 p-5">
        {["postersplus", "xrdb"].includes(value.source) && (
          <Field label={t("Server URL")} htmlFor="poster-url" error={refused.baseUrl}>
            <Input
              id="poster-url"
              value={value.baseUrl}
              placeholder={
                value.source === "postersplus" ? "https://postersplus.example/poster?…" : undefined
              }
              spellCheck={false}
              onChange={(e) => {
                const next = { ...value, baseUrl: e.target.value };
                const pasted = (e.nativeEvent as InputEvent).inputType === "insertFromPaste";
                onChange(pasted ? hideLinkKeys(next) : next);
              }}
              onBlur={() => {
                const next = hideLinkKeys(value);
                if (next !== value) onChange(next);
              }}
            />
          </Field>
        )}
        {value.source === "xrdb" && (
          <Field label={t("Profile")} htmlFor="poster-profile">
            <Input
              id="poster-profile"
              value={value.profile ?? ""}
              onChange={(e) => onChange({ ...value, profile: e.target.value })}
            />
          </Field>
        )}
        {(service.key || service.template) && (
          <Field label={t("API key")} htmlFor="poster-key" error={refused.apiKey}>
            <SecretInput
              id="poster-key"
              value={value.apiKey}
              onChange={(apiKey) => onChange({ ...value, apiKey })}
            />
          </Field>
        )}
        {(service.template || value.source === "betterposters") && (
          <Field
            label={t("Poster URL template")}
            htmlFor="poster-template"
            error={refused.urlTemplate}
          >
            <SecretInput
              id="poster-template"
              value={value.urlTemplate}
              onChange={(urlTemplate) => onChange({ ...value, urlTemplate })}
            />
          </Field>
        )}
      </div>
    </SettingsSection>
  );
}
export function PosterAccounts({
  locked,
  children,
  tab = "overview",
  onEnabled,
}: {
  locked: boolean;
  children?: (cards: ReactNode, savedNote: ReactNode) => ReactNode;
  tab?: string;
  onEnabled?: (flags: Record<string, boolean>) => void;
}) {
  const config = useAsync(async () => normalizePosters((await api.getConfig()).posters), []);
  const [draft, setDraft] = useState<Posters | null>(null);
  const [editing, setEditing] = useState<Posters | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [saving, setSaving] = useState(false);
  const [saved, setSaved] = useState(false);
  const refused = refusal(error, (draft ?? editing)?.source ?? "");
  useInlineConfigError(error, refused.named);
  useEffect(() => {
    if (config.data)
      onEnabled?.(
        Object.fromEntries(
          POSTER_SERVICES.map((s) => [s.id, !!config.data?.accounts?.[s.id]?.enabled]),
        ),
      );
  }, [config.data, onEnabled]);
  useEffect(() => {
    setEditing(config.data?.accounts?.[tab] ?? null);
  }, [tab, config.data]);
  useEffect(() => {
    setSaved(false);
  }, [tab]);
  async function save(account: Posters) {
    if (!config.data) return;
    setSaving(true);
    setError(null);
    try {
      const latest = normalizePosters((await api.getConfig()).posters);
      const next = {
        ...latest,
        accounts: { ...latest.accounts, [account.source]: account },
      };
      if (!account.enabled && next.source === account.source) next.source = "tmdb";
      const result = await apiFetch<{ value: Posters }>("/config/posters", {
        method: "PUT",
        body: JSON.stringify(posterPayload(next)),
      });
      config.setData(normalizePosters(result.value));
      setDraft(null);
      setSaved(true);
      toast.success(t("Poster provider saved"));
    } catch (e) {
      setError(e);
      if (!draft && !editing) {
        toast.error(t("Couldn't save the change"), { description: errorMessage(e) });
      }
    } finally {
      setSaving(false);
    }
  }
  const accountOf = (id: string) => ({
    ...emptyPoster,
    ...config.data?.accounts?.[id],
    source: id,
  });
  // A disabled provider has no tab yet: its setup opens the shared drawer form.
  const openSetup = (id: string) => {
    setError(null);
    setDraft({ ...accountOf(id), enabled: true });
  };
  const cards = POSTER_SERVICES.map((service) => {
    const stored = config.data?.accounts?.[service.id];
    const enabled = stored?.enabled === true;
    const toggle = (next: boolean) => {
      // After a first save the server lists every provider, the ones never set up with
      // empty fields.
      if (next && (service.needs ? !stored?.[service.needs] : !stored)) openSetup(service.id);
      else void save({ ...accountOf(service.id), enabled: next });
    };
    return (
      <IntegrationAppCard
        key={service.id}
        identity={{ id: service.id, name: service.name }}
        logo={<IntegrationMark id={service.id} />}
        description={service.description}
        enabled={enabled}
        busy={saving || !config.data}
        disabled={locked}
        configureDisabled={locked}
        status={
          <Badge variant={enabled ? "success" : "secondary"}>{enabled ? t("On") : t("Off")}</Badge>
        }
        onToggle={toggle}
        configureHref={enabled ? "/services/" + service.id : undefined}
        configureLabel={t(enabled ? "Manage {app}" : "Set up {app}", { app: service.name })}
        onConfigure={() => openSetup(service.id)}
      />
    );
  });
  const savedNote = saved ? (
    <p className="text-sm text-fg-muted" role="status">
      {t("Apps reload posters the next time they open a library; some may need to be restarted.")}
    </p>
  ) : null;
  const service = POSTER_SERVICES.find((s) => s.id === tab);
  return (
    <>
      {children?.(cards, savedNote)}
      {editing && service && (
        <>
          <IntegrationTab
            id={tab}
            name={service.name}
            enabled={!!config.data?.accounts?.[tab]?.enabled}
            onToggle={(on) => void save({ ...editing, enabled: on })}
            disabled={saving || locked}
            href="/metadata/artwork"
            usage={t("Use {app} posters in Metadata › Artwork.", {
              app: service.name,
            })}
            current={config.data?.source === tab}
          >
            <PosterAccountForm value={editing} refused={refused.at} onChange={setEditing} />
            {savedNote}
          </IntegrationTab>
          <SaveBar
            dirty={JSON.stringify(editing) !== JSON.stringify(config.data?.accounts?.[tab])}
            saving={saving}
            error={refused.rest}
            onSave={() => save(editing)}
            onDiscard={() => setEditing(config.data?.accounts?.[tab] ?? null)}
          />
        </>
      )}
      <Drawer
        open={!!draft}
        onClose={() => {
          if (!saving) setDraft(null);
        }}
        title={t("Set up {app}", {
          app: POSTER_SERVICES.find((s) => s.id === draft?.source)?.name ?? "",
        })}
        footer={
          <IntegrationSetupFooter
            disabled={saving}
            onCancel={() => setDraft(null)}
            onSave={() => {
              if (draft) void save(draft);
            }}
          />
        }
      >
        {refused.rest ? <MutationError error={refused.rest} /> : null}
        {draft && <PosterAccountForm value={draft} refused={refused.at} onChange={setDraft} />}
      </Drawer>
    </>
  );
}

export function posterPayload(p: Posters) {
  return {
    ...p,
    accounts: Object.fromEntries(
      Object.entries(p.accounts ?? {}).map(([id, a]) => [
        id,
        {
          enabled: a.enabled,
          baseUrl: a.baseUrl,
          apiKey: a.apiKey,
          urlTemplate: a.urlTemplate,
          profile: a.profile ?? "",
        },
      ]),
    ),
  };
}
