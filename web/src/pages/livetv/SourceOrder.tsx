import { Button, cn, toast } from "@braedonsaunders/appkit-ui";
import { ArrowDownWideNarrow, Activity, Monitor, Sparkles } from "lucide-react";
import { useEffect, useState } from "react";
import { Drawer } from "../../components/Drawer";
import { t } from "../../i18n";
import { apiFetch, errorMessage } from "../../lib/api";
import type { TidyGroup } from "./tidy";

type Preference = "automatic" | "resolution" | "motion";
type Example = {
  channel: string;
  input: string;
  height: number;
  scan?: "p" | "i";
  rate: number;
  manual: boolean;
};
type Order = { preference: Preference; examples: Record<Preference, Example> | null };

export function SourceOrder({ group, disabled }: { group: TidyGroup; disabled: boolean }) {
  const [open, setOpen] = useState(false);
  const [order, setOrder] = useState<Order>();
  const [choice, setChoice] = useState<Preference>("automatic");
  const [error, setError] = useState("");
  const [saving, setSaving] = useState(false);
  const body = JSON.stringify({ group });
  useEffect(() => {
    if (!open) return;
    const controller = new AbortController();
    setOrder(undefined);
    setError("");
    apiFetch<Order>("/livetv/source-order", { method: "POST", body, signal: controller.signal })
      .then((data) => {
        if (controller.signal.aborted) return;
        setOrder(data);
        setChoice(data.preference);
      })
      .catch((e) => {
        if (!controller.signal.aborted) setError(errorMessage(e));
      });
    return () => controller.abort();
  }, [open, body]);
  async function save() {
    setSaving(true);
    try {
      await apiFetch("/livetv/source-order", {
        method: "POST",
        body: JSON.stringify({ group, preference: choice }),
      });
      toast.success(t("Source order saved"));
      setOpen(false);
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setSaving(false);
    }
  }
  const example = order?.examples?.[choice];
  const choices = [
    [
      "automatic",
      Sparkles,
      t("Automatic"),
      "ownerGroupId" in group
        ? t(
            "Follows the provider group's choice. Without one: smooth motion for events, the sharper picture for everything else.",
          )
        : t("Smooth motion for events, the sharper picture for everything else."),
    ],
    ["resolution", Monitor, t("Resolution"), t("The sharper picture first.")],
    ["motion", Activity, t("Smooth motion"), t("The higher frame rate first, from 720p up.")],
  ] as const;
  return (
    <>
      <Button size="sm" variant="outline" disabled={disabled} onClick={() => setOpen(true)}>
        <ArrowDownWideNarrow size={16} />
        {t("Source order")}
      </Button>
      <Drawer
        open={open}
        onClose={() => {
          if (!saving) setOpen(false);
        }}
        title={t("Source order")}
        size="sm"
        footer={
          <div className="flex justify-end gap-2">
            <Button variant="ghost" disabled={saving} onClick={() => setOpen(false)}>
              {t("Cancel")}
            </Button>
            <Button disabled={saving || !order || choice === order.preference} onClick={save}>
              {t("Save")}
            </Button>
          </div>
        }
      >
        <div className="space-y-5 text-sm">
          {"group" in group && group.group && (
            <div className="break-words text-lg font-semibold">{group.group}</div>
          )}
          <p className="text-fg-muted">
            {t(
              "Which source a channel starts with when it has more than one. An order you set by hand comes before this.",
            )}
          </p>
          {error && (
            <p role="alert" className="text-danger">
              {error}
            </p>
          )}
          {order ? (
            <>
              <fieldset className="space-y-2" disabled={saving}>
                <legend className="sr-only">{t("Source order")}</legend>
                {choices.map(([key, Icon, label, help]) => (
                  <label
                    key={key}
                    className={cn(
                      "flex cursor-pointer items-start gap-3 rounded-xl border p-4",
                      choice === key
                        ? "border-primary bg-primary/5"
                        : "border-border hover:bg-bg-subtle",
                    )}
                  >
                    <Icon size={18} className="mt-0.5 shrink-0 text-fg-muted" />
                    <span className="flex-1">
                      <span className="block font-semibold">{label}</span>
                      <span className="mt-1 block text-fg-muted">{help}</span>
                    </span>
                    <input
                      type="radio"
                      name="source-order"
                      checked={choice === key}
                      onChange={() => setChoice(key)}
                      className="mt-1 accent-primary"
                    />
                  </label>
                ))}
              </fieldset>
              <div className="rounded-xl bg-bg-subtle p-4" aria-live="polite">
                <h3 className="font-semibold">{t("First choice")}</h3>
                {example ? (
                  <>
                    <p className="mt-2 break-words text-fg-muted">{example.channel}</p>
                    <p className="mt-1 break-words font-medium">
                      {[
                        example.input,
                        example.height > 0 &&
                          (example.scan
                            ? example.height + example.scan
                            : t("{height} lines", { height: String(example.height) })),
                        example.rate > 0 &&
                          t("{rate} fps", { rate: String(Math.round(example.rate * 100) / 100) }),
                        example.manual && t("Manual order"),
                      ]
                        .filter(Boolean)
                        .join(" · ")}
                    </p>
                  </>
                ) : (
                  <p className="mt-1 text-fg-muted">
                    {t("Shown once a channel in this group has played.")}
                  </p>
                )}
              </div>
              <p className="text-xs text-fg-muted">
                {t("Applies from the next start. Your own groups win over provider groups.")}{" "}
                {t(
                  "When all of a provider's lines are in use, a source that is already running is shared first.",
                )}
              </p>
            </>
          ) : (
            !error && <span>{t("Loading…")}</span>
          )}
        </div>
      </Drawer>
    </>
  );
}
