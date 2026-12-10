import { Button, Input, Label, SettingsSection, Textarea } from "@braedonsaunders/appkit-ui";
import { useEffect, useId, useMemo, useState, type FormEvent } from "react";
import { t } from "../../i18n";
import { contactFieldMessage, type ContactFields } from "../../lib/contact";

export type ViewerContact = Required<
  Pick<ContactFields, "email" | "discord" | "whatsapp" | "telegram" | "note">
>;

const KEYS = ["email", "discord", "whatsapp", "telegram", "note"] as const;
const NOTE_MAX = 280;

/** Any shape from the server, as the form's five strings. */
export function asViewerContact(value: unknown): ViewerContact {
  const raw = (value && typeof value === "object" ? value : {}) as Record<string, unknown>;
  const pick = (key: keyof ViewerContact) => {
    const v = raw[key];
    return typeof v === "string" ? v : "";
  };
  return {
    email: pick("email"),
    discord: pick("discord"),
    whatsapp: pick("whatsapp"),
    telegram: pick("telegram"),
    note: pick("note"),
  };
}

/** Fields the server refused, from an error carrying `fields: [{ field }]`. */
function refusedFields(err: unknown): string[] {
  const fields = (err as { fields?: { field?: string }[] } | null)?.fields;
  return Array.isArray(fields) ? fields.map((f) => f.field ?? "").filter(Boolean) : [];
}

/**
 * The five contact fields with a Save button. The server validates; a
 * refused field shows what to fix beside it.
 */
export function ContactInfoFields({
  initial,
  save,
  onSaved,
  onCancel,
}: {
  initial: ViewerContact;
  save: (value: ViewerContact) => Promise<unknown>;
  onSaved?: (value: ViewerContact) => void;
  onCancel?: () => void;
}) {
  const id = useId();
  const [stored, setStored] = useState(initial);
  const [draft, setDraft] = useState(initial);
  const [busy, setBusy] = useState(false);
  const [saved, setSaved] = useState(false);
  const [failed, setFailed] = useState(false);
  const [refused, setRefused] = useState<string[]>([]);
  const dirty = KEYS.some((key) => draft[key] !== stored[key]);

  async function submit(e: FormEvent) {
    e.preventDefault();
    setBusy(true);
    setSaved(false);
    setFailed(false);
    setRefused([]);
    try {
      const next = asViewerContact(await save(draft));
      setStored(next);
      setDraft(next);
      setSaved(true);
      onSaved?.(next);
    } catch (err) {
      const fields = refusedFields(err);
      setRefused(fields);
      if (!fields.length) setFailed(true);
    } finally {
      setBusy(false);
    }
  }

  const change = (key: keyof ViewerContact, value: string) => {
    setSaved(false);
    setDraft((prev) => ({ ...prev, [key]: value }));
  };
  const field = (
    key: Exclude<keyof ViewerContact, "note">,
    label: string,
    placeholder: string,
    type = "text",
  ) => {
    const error = refused.includes(key) ? contactFieldMessage(key) : undefined;
    return (
      <div className="space-y-1.5">
        <Label htmlFor={`${id}-${key}`}>{label}</Label>
        <Input
          id={`${id}-${key}`}
          type={type}
          value={draft[key]}
          placeholder={placeholder || undefined}
          autoComplete="off"
          aria-invalid={error ? true : undefined}
          aria-describedby={error ? `${id}-${key}-error` : undefined}
          onChange={(e) => change(key, e.currentTarget.value)}
        />
        {error ? (
          <p id={`${id}-${key}-error`} role="alert" className="text-xs text-danger">
            {error}
          </p>
        ) : null}
      </div>
    );
  };
  const noteError = refused.includes("note") ? contactFieldMessage("note") : undefined;

  return (
    <form className="space-y-4" noValidate onSubmit={(e) => void submit(e)}>
      <div className="grid gap-4 sm:grid-cols-2">
        {field("email", t("Email"), "name@example.com", "email")}
        {field("discord", "Discord", "")}
        {field("whatsapp", "WhatsApp", "+15551234567", "tel")}
        {field("telegram", "Telegram", "@username")}
      </div>
      <div className="space-y-1.5">
        <Label htmlFor={`${id}-note`}>{t("Note")}</Label>
        <Textarea
          id={`${id}-note`}
          rows={2}
          maxLength={NOTE_MAX}
          value={draft.note}
          aria-invalid={noteError ? true : undefined}
          onChange={(e) => change("note", e.currentTarget.value)}
        />
        <p
          role={noteError ? "alert" : undefined}
          className={noteError ? "text-xs text-danger" : "text-xs text-fg-muted"}
        >
          {noteError ??
            t("{count} of {max} characters", { count: draft.note.length, max: NOTE_MAX })}
        </p>
      </div>
      <div className="flex flex-wrap items-center justify-end gap-3">
        {saved ? (
          <p role="status" className="text-sm text-fg-muted">
            {t("Saved")}
          </p>
        ) : null}
        {failed ? (
          <p role="alert" className="text-sm text-danger">
            {t("The request could not be completed. Try again.")}
          </p>
        ) : null}
        {onCancel ? (
          <Button type="button" variant="ghost" disabled={busy} onClick={onCancel}>
            {t("Cancel")}
          </Button>
        ) : null}
        <Button type="submit" disabled={busy || !dirty}>
          {busy ? t("Saving…") : t("Save")}
        </Button>
      </div>
    </form>
  );
}

/** Calls GET and PUT /ether/api/me/contact-info with the portal session. */
export function portalContactInfo(token: string) {
  const call = async (body?: ViewerContact): Promise<unknown> => {
    const res = await fetch("/ether/api/me/contact-info", {
      method: body ? "PUT" : "GET",
      headers: {
        Authorization: `Bearer ${token}`,
        ...(body ? { "Content-Type": "application/json", "X-Ether-Request": "1" } : {}),
      },
      ...(body ? { body: JSON.stringify(body) } : {}),
    });
    const text = await res.text();
    const data = text ? (JSON.parse(text) as unknown) : null;
    if (!res.ok) {
      const fields = (data as { error?: { fields?: unknown } } | null)?.error?.fields;
      throw Object.assign(new Error(String(res.status)), {
        fields: Array.isArray(fields) ? fields : undefined,
      });
    }
    return data;
  };
  return { load: () => call(), save: (value: ViewerContact) => call(value) };
}

/**
 * "Your contact info" on /ether/me: the viewer's own email, Discord,
 * WhatsApp, Telegram and a note, for the owner only.
 */
export function YourContactInfo({ token }: { token: string }) {
  // i18n: memo holds no copy
  const calls = useMemo(() => portalContactInfo(token), [token]);
  const [stored, setStored] = useState<ViewerContact | null>(null);
  const [failed, setFailed] = useState(false);
  useEffect(() => {
    let active = true;
    setStored(null);
    setFailed(false);
    calls
      .load()
      .then((value) => active && setStored(asViewerContact(value)))
      .catch(() => active && setFailed(true));
    return () => {
      active = false;
    };
  }, [calls]);
  return (
    <SettingsSection
      title={t("Your contact info")}
      description={t("Only the server owner sees this.")}
    >
      <div className="px-5 py-4">
        {stored ? (
          <ContactInfoFields initial={stored} save={calls.save} />
        ) : (
          <p role="status" className="text-sm text-fg-muted">
            {failed ? t("The request could not be completed. Try again.") : t("Loading…")}
          </p>
        )}
      </div>
    </SettingsSection>
  );
}
