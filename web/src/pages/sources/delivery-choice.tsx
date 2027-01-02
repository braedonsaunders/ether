import { t } from "../../i18n";
import { api } from "../../lib/api";
import type { EtherConfig, MediaDelivery } from "../../lib/types";
import { SchemaField } from "../settings/SchemaForm";

/** What "Like the server" is called while the field is edited; never saved. */
const SERVER = "server";

function deliveryHelp(kind: string, service: string): string {
  const help = [
    t("Applies to every {service} account.", { service }),
    t("With Auto or Redirect, {service} sees the viewer's address.", { service }),
    kind === "realdebrid" ? t("It can block an account used from several addresses at once.") : "",
  ];
  return help.filter(Boolean).join(" ");
}

export type DeliveryMode = MediaDelivery | typeof SERVER;

// Only Debridge inherits the server setting. Other services relay by default.
export function defaultDelivery(kind: string): DeliveryMode {
  return kind === "debridge" ? SERVER : "relay";
}

export async function saveDelivery(kind: string, mode: DeliveryMode) {
  // The section endpoint replaces the whole map. Preserve other services' latest choices.
  const { value } = await api.getSection<EtherConfig["server"]>("server");
  const modes = { ...value.mediaDeliveryProviders };
  if (mode === SERVER || mode === defaultDelivery(kind)) delete modes[kind];
  else modes[kind] = mode;
  await api.putSection("server", { mediaDeliveryProviders: modes });
}

export function DeliveryChoice({
  kind,
  service,
  value,
  disabled,
  onChange,
}: {
  kind: string;
  service: string;
  value: DeliveryMode;
  disabled: boolean;
  onChange: (value: DeliveryMode) => void;
}) {
  return (
    <div className="rounded-md border border-border">
      <SchemaField
        def={{
          key: "mediaDeliveryProviders",
          label: t("Media delivery"),
          kind: "select",
          help: deliveryHelp(kind, service),
          options: [
            ...(defaultDelivery(kind) === SERVER
              ? [{ value: SERVER, label: t("Like the server") }]
              : []),
            { value: "relay", label: t("Relay through Ether") },
            { value: "auto", label: t("Auto") },
            { value: "redirect", label: t("Redirect to the source") },
          ],
        }}
        value={value}
        path="server.mediaDeliveryProviders"
        disabled={disabled}
        onChange={(value) => onChange(value as DeliveryMode)}
      />
    </div>
  );
}
