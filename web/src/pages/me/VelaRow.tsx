import { buttonVariants } from "@braedonsaunders/appkit-ui";
import { useEffect, useState, type MouseEvent } from "react";
import { VelaMark } from "../../components/integration-brands";
import { t } from "../../i18n";
import { playerURL, type WebPlayers } from "../../lib/webPlayer";
import { request } from "./portal-request";

const velaIn = (reply: WebPlayers | undefined) =>
  playerURL(reply?.available ? reply.players?.find(({ id }) => id === "vela")?.url : undefined);

/** Vela's address while this server really serves it, else "". */
export function useVela(token: string): string {
  const [address, setAddress] = useState("");
  useEffect(() => {
    let active = true;
    setAddress("");
    if (!token) return;
    request<WebPlayers>("/web-player", token)
      .then((reply) => active && setAddress(velaIn(reply)?.href ?? ""))
      .catch(() => {
        // No Vela, or a server that cannot say: the list stays as it is.
      });
    return () => {
      active = false;
    };
  }, [token]);
  return address;
}

/** Ether's own app needs no set-up: it opens signed in as this viewer. */
export function VelaRow({ address, token }: { address: string; token: string }) {
  async function open(event: MouseEvent<HTMLAnchorElement>) {
    // A new window or a background tab stays the browser's own business.
    if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
    event.preventDefault();
    const tab = window.open("about:blank", "_blank");
    if (tab) tab.opener = null;
    let target = address;
    try {
      const reply = await request<WebPlayers>("/web-player?app=vela", token, {});
      target = velaIn(reply)?.href ?? address;
    } catch {
      // Vela asks for a sign-in itself.
    }
    if (tab) tab.location.replace(target);
    else window.location.assign(target);
  }
  return (
    <li className="flex flex-wrap items-center gap-3 px-5 py-3">
      <span aria-hidden className="shrink-0">
        <VelaMark />
      </span>
      <span className="min-w-0 flex-[1_1_7rem]">
        <span className="block text-sm font-medium text-fg">Vela</span>
        <span className="block text-sm text-fg-muted">{t("Ether's own app")}</span>
      </span>
      <a
        className={buttonVariants({ size: "sm" })}
        href={address}
        target="_blank"
        rel="noreferrer"
        aria-label={t("Open Vela")}
        onClick={(event) => void open(event)}
      >
        {t("Open")}
      </a>
    </li>
  );
}
