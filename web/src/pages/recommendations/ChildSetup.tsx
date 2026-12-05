import { Button, Input, Spinner, toast } from "@braedonsaunders/appkit-ui";
import { useState } from "react";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel } from "../../components/feedback";
import { viewerName } from "../../components/pickers";
import { t } from "../../i18n";
import { api, apiFetch, errorMessage } from "../../lib/api";
import type { Viewer } from "../../lib/contract";
import { useAsync } from "../../lib/hooks";
import { librariesApi } from "../libraries/api";
import { KID_PRESETS, normalizePolicy, type SafetyPolicy } from "../viewers/shared";

type Preset = "preschool" | "family" | "teens";

function presetDescription(preset: Preset) {
  switch (preset) {
    case "preschool":
      return t("TV-Y and below. Bedtime starts at 7 pm.");
    case "family":
      return t("PG and below. Bedtime starts at 8 pm.");
    case "teens":
      return t("PG-13 and below. Bedtime starts at 10 pm.");
  }
}

export function ChildSetup({
  viewer,
  pageName,
  onClose,
  onSavePage,
}: {
  viewer: Viewer;
  pageName: string;
  onClose: () => void;
  onSavePage: (rating: string) => Promise<void>;
}) {
  const setup = useAsync(
    async (signal) => {
      const [users, libraries] = await Promise.all([api.users(), librariesApi.list(signal)]);
      const user = users.find((entry) => entry.id === viewer.id);
      if (!user || user.isOwner) throw new Error(t("This viewer’s limits aren’t available."));
      const allowed = user.allowedLibraries ?? [];
      return {
        libraries,
        allowed: libraries
          .filter(
            (library) =>
              (!allowed.length || allowed.includes(library.id)) &&
              !/\b(adult|xxx|nsfw)\b/i.test(library.name),
          )
          .map((library) => library.id),
      };
    },
    [viewer.id],
  );
  const [preset, setPreset] = useState<Preset>("family");
  const [allowed, setAllowed] = useState<number[]>();
  const [saving, setSaving] = useState(false);
  const selected = allowed ?? setup.data?.allowed ?? [];
  const save = async () => {
    setSaving(true);
    try {
      const { maxContentRating, ...policy } = await apiFetch<
        Partial<SafetyPolicy> & { maxContentRating: string }
      >(`/safety/policies/presets/kids?age=${preset}`);
      await api.updateUser(viewer.id, { maxContentRating, allowedLibraries: selected });
      await apiFetch(`/safety/policies/${viewer.id}`, {
        method: "PUT",
        body: JSON.stringify(normalizePolicy(policy)),
      });
      await onSavePage(maxContentRating);
      onClose();
    } catch (error) {
      toast.error(t("Couldn’t finish setup. You can try again."), {
        description: errorMessage(error),
      });
    } finally {
      setSaving(false);
    }
  };
  return (
    <Drawer
      open
      onClose={() => {
        if (!saving) onClose();
      }}
      title={t("Set up {viewer} as a child", { viewer: viewerName(viewer) })}
      size="md"
      footer={
        <>
          <Button variant="ghost" disabled={saving} onClick={onClose}>
            {t("Cancel")}
          </Button>
          <Button disabled={saving || !setup.data || !selected.length} onClick={() => void save()}>
            {saving ? t("Saving…") : t("Save")}
          </Button>
        </>
      }
    >
      {setup.error ? (
        <ErrorPanel error={setup.error} onRetry={() => void setup.reload()} />
      ) : !setup.data ? (
        <Spinner size={20} label={t("Loading…")} />
      ) : (
        <div className="space-y-5">
          <fieldset disabled={saving} className="space-y-2">
            <legend className="mb-2 font-semibold">{t("Parental controls")}</legend>
            <p className="text-sm text-fg-muted">
              {t("The preset replaces this viewer’s current limits and allowed times.")}
            </p>
            {KID_PRESETS.map((option) => (
              <label
                key={option.value}
                className="flex items-start gap-3 rounded-lg border border-border p-3 text-sm"
              >
                <Input
                  type="radio"
                  name="child-preset"
                  className="mt-0.5 size-4"
                  checked={preset === option.value}
                  onChange={() => setPreset(option.value)}
                />
                <span>
                  <span className="block font-medium">{option.label}</span>
                  <span className="text-fg-muted">{presetDescription(option.value)}</span>
                </span>
              </label>
            ))}
          </fieldset>
          <fieldset disabled={saving} className="space-y-2">
            <legend className="mb-2 font-semibold">{t("Libraries this viewer can open")}</legend>
            <p className="text-sm text-fg-muted">
              {t("Check the libraries this viewer should be allowed to open.")}
            </p>
            <div className="grid gap-2 sm:grid-cols-2">
              {setup.data.libraries.map((library) => (
                <label key={library.id} className="flex items-center gap-2 text-sm">
                  <Input
                    type="checkbox"
                    className="size-4"
                    checked={selected.includes(library.id)}
                    onChange={(event) =>
                      setAllowed(
                        event.currentTarget.checked
                          ? [...selected, library.id]
                          : selected.filter((id) => id !== library.id),
                      )
                    }
                  />
                  {library.name}
                </label>
              ))}
            </div>
            {!selected.length ? (
              <p className="text-sm text-warning">
                {t("Choose at least one library to keep open.")}
              </p>
            ) : null}
          </fieldset>
          <p className="rounded-lg bg-primary-subtle p-3 text-sm">
            {t("On {page}, this viewer will only see fixed rows they can access.", {
              page: pageName,
            })}
          </p>
        </div>
      )}
    </Drawer>
  );
}
