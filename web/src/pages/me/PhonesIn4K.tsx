import { SettingsSection, Switch } from "@braedonsaunders/appkit-ui";
import { useEffect, useState } from "react";
import { SettingsRow } from "../../components/SettingsRow";
import { t } from "../../i18n";
import { request } from "./portal-request";

type Phone = { id: string; name: string; app: string; allowed: boolean };
type Phones = { locked: boolean; downloadMaxHeight?: number; devices: Phone[] };

/**
 * The viewer's own Android phones that Ether holds at 1080p, each with a switch
 * to allow 4K. Nothing shows when there is no such phone.
 */
export function PhonesIn4K({ token }: { token: string }) {
  const [phones, setPhones] = useState<Phones>();
  const [busy, setBusy] = useState("");
  const [failed, setFailed] = useState(false);

  useEffect(() => {
    const stop = new AbortController();
    setPhones(undefined);
    request<Phones>("/devices/4k", token, undefined, undefined, stop.signal)
      .then(setPhones)
      // The list is an extra: signing devices out must work without it.
      .catch(() => undefined);
    return () => stop.abort();
  }, [token]);

  if (!phones?.devices.length) return null;

  async function change(phone: Phone) {
    setBusy(phone.id);
    setFailed(false);
    try {
      setPhones(
        await request<Phones>(
          "/devices/4k",
          token,
          { id: phone.id, allowed: !phone.allowed },
          "PUT",
        ),
      );
    } catch {
      setFailed(true);
    } finally {
      setBusy("");
    }
  }

  return (
    <SettingsSection
      title={t("Prefer 4K on your phones and tablets")}
      description={
        phones.locked
          ? t("The server owner turned this off.")
          : t(
              "Android phones and tablets get up to 1080p unless the app reports more. Turn this on to get 4K when there is a 4K version. If videos stutter or don't start, turn it off.",
            )
      }
    >
      {phones.devices.map((phone) => (
        <SettingsRow
          key={phone.id}
          title={phone.name}
          description={phone.app}
          control={
            <Switch
              aria-label={t("Prefer 4K on {device}", { device: phone.name })}
              checked={phone.allowed && !phones.locked}
              disabled={phones.locked || busy !== ""}
              onChange={() => void change(phone)}
            />
          }
        />
      ))}
      {phones.downloadMaxHeight && !phones.locked ? (
        <p className="px-5 py-4 text-sm text-fg-muted">
          {t("This is for playing. Downloads stay at up to {height}p.", {
            height: phones.downloadMaxHeight,
          })}
        </p>
      ) : null}
      {failed ? (
        <p role="alert" className="px-5 py-4 text-sm text-danger">
          {t("The request could not be completed. Try again.")}
        </p>
      ) : null}
    </SettingsSection>
  );
}
