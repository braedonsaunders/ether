import { DashboardPanel } from "@braedonsaunders/appkit-dashboard/primitives";
import { Button } from "@braedonsaunders/appkit-ui";
import { Contact } from "lucide-react";
import { useCallback, useState } from "react";
import { ContactLinks } from "../../components/ContactLinks";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { t } from "../../i18n";
import { apiFetch } from "../../lib/api";
import { hasContact } from "../../lib/contact";
import { useAsync } from "../../lib/hooks";
import { asViewerContact, ContactInfoFields, type ViewerContact } from "../me/ContactInfo";

/**
 * The viewer's own contact details on their Overview. Only the owner sees
 * them (administrators do not); the owner can correct them here.
 */
export function ViewerContactCard({ viewerId }: { viewerId: number }) {
  const path = `/viewers/${viewerId}/contact-info`;
  const state = useAsync(
    (signal) => apiFetch<unknown>(path, { signal }).then(asViewerContact),
    [path],
  );
  const [editing, setEditing] = useState(false);
  const [saved, setSaved] = useState<ViewerContact | null>(null);
  const save = useCallback(
    (value: ViewerContact) =>
      apiFetch<unknown>(path, { method: "PUT", body: JSON.stringify(value) }),
    [path],
  );
  const contact = saved ?? state.data;
  return (
    <DashboardPanel title={t("Contact")} icon={<Contact size={16} />}>
      {state.error ? (
        <ErrorPanel error={state.error} onRetry={() => void state.reload()} />
      ) : !contact ? (
        <LoadingRows rows={2} />
      ) : editing ? (
        <ContactInfoFields
          initial={contact}
          save={save}
          onSaved={(next) => {
            setSaved(next);
            setEditing(false);
          }}
          onCancel={() => setEditing(false)}
        />
      ) : (
        <div className="space-y-3">
          {hasContact(contact) ? (
            <ContactLinks contact={contact} />
          ) : (
            <p className="text-sm text-fg-muted">
              {t("No contact info yet. Viewers can add theirs on the viewer portal.")}
            </p>
          )}
          <div className="flex items-center justify-between gap-3">
            <p className="text-xs text-fg-muted">{t("Only you see this.")}</p>
            <Button type="button" variant="outline" size="sm" onClick={() => setEditing(true)}>
              {t("Edit")}
            </Button>
          </div>
        </div>
      )}
    </DashboardPanel>
  );
}
