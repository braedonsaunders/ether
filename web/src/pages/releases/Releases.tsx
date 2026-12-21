import { useState } from "react";
import { Navigate, useLocation, useParams, useSearchParams } from "react-router-dom";
import { WhoGetsWhat } from "./WhoGetsWhat";
import { localized, t, tc } from "../../i18n";
import { ConfigSection } from "../../components/ConfigSection";
import { DomainPage, SubtabNav, useRouteTab } from "../../components/layout";
import { RELEASE_SEARCH } from "../settings/schema";
import { StartSpeed } from "../playback/StartSpeed";
import { BlocklistSettings, BlocklistTab } from "./Blocklist";
import { HistoryTab } from "./History";
import { KeptTab } from "./Kept";
import { PinnedSettings, PinnedTab } from "./Pinned";
import { QualityTab } from "./Quality";
import { RulesTab } from "./Rules";

const TABS = localized(
  () =>
    [
      { key: "profiles", label: t("Profiles") },
      { key: "rules", label: t("Rules") },
      { key: "check", label: t("Who gets what") },
      { key: "searching", label: t("Searching") },
      { key: "blocklist", label: t("Blocklist") },
      { key: "kept", label: tc("kept titles tab", "Kept") },
      { key: "history", label: t("History") },
    ] as const,
);

/** Which release Ether picks for each play, and why. */
export default function Releases() {
  const tab = useRouteTab(TABS);
  const [params, setParams] = useSearchParams();
  const section = params.get("section");
  const settings = section === "settings";
  const { hash } = useLocation();
  // The pin settings load when first opened and then stay mounted (hidden)
  // while Kept is open, so an unsaved edit survives a sub-tab switch.
  const [settingsKept, setSettingsKept] = useState(false);
  if (tab === "kept" && settings && !settingsKept) setSettingsKept(true);
  if (tab !== "kept" && settingsKept) setSettingsKept(false);
  // Pins moved inside Kept; the old address lands there with its query.
  if (useParams().tab === "pinned") {
    const next = new URLSearchParams(params);
    next.set("section", settings ? "settings" : "pinned");
    return <Navigate to={`/releases/kept?${next}${hash}`} replace />;
  }
  return (
    <DomainPage title={t("Releases")} base="/releases" tabs={TABS} active={tab}>
      {tab === "check" ? <WhoGetsWhat /> : null}
      {tab === "profiles" ? <QualityTab /> : null}
      {tab === "rules" ? <RulesTab /> : null}
      {tab === "searching" ? (
        <>
          <StartSpeed />
          <ConfigSection
            configKey="resolver"
            endpoint="resolver"
            groups={RELEASE_SEARCH}
            label={t("Searching")}
          />
        </>
      ) : null}
      {tab === "kept" ? (
        <SubtabNav
          ariaLabel={tc("kept titles tab", "Kept")}
          active={settings ? "settings" : section === "pinned" ? "pinned" : "list"}
          onSelect={(key) =>
            setParams(
              key === "list" ? new URLSearchParams() : new URLSearchParams({ section: key }),
            )
          }
          tabs={[
            { key: "list", label: t("Kept titles") },
            { key: "pinned", label: t("Pinned releases") },
            { key: "settings", label: t("Settings") },
          ]}
        />
      ) : null}
      {tab === "blocklist" ? (
        <SubtabNav
          ariaLabel={t("Blocklist")}
          active={settings ? "settings" : "list"}
          onSelect={(key) => {
            const next = new URLSearchParams(params);
            if (key === "settings") next.set("section", "settings");
            else next.delete("section");
            setParams(next);
          }}
          tabs={[
            { key: "settings", label: t("Settings") },
            { key: "list", label: t("Blocked releases") },
          ]}
        />
      ) : null}
      {tab === "blocklist" ? <BlocklistSettings hidden={!settings} /> : null}
      {tab === "blocklist" && !settings ? <BlocklistTab /> : null}
      {tab === "kept" && settingsKept ? (
        <div hidden={!settings}>
          <PinnedSettings />
        </div>
      ) : null}
      {tab === "kept" && section === "pinned" ? <PinnedTab /> : null}
      {tab === "kept" && !settings && section !== "pinned" ? <KeptTab /> : null}
      {tab === "history" ? <HistoryTab /> : null}
    </DomainPage>
  );
}
