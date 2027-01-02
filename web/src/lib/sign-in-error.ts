import { t } from "../i18n";

export function signInAdmissionMessage(code: string | undefined): string | undefined {
  if (code === "client_address_unknown") {
    return t(
      "Ether couldn’t tell where this sign-in came from. Ask the server owner to add the reverse proxy to the trusted proxy list.",
    );
  }
}
