import { SearchSelect } from "@braedonsaunders/appkit-ui";
import { ScrubNumber } from "../../../components/studio";
import { t } from "../../../i18n";
import { searchSelectLabels } from "../../../i18n/appkit-labels";
import type { LandscapeLook } from "../model";

type Props = {
  look: LandscapeLook;
  layer: "landscape-shade" | "ribbon" | "logo" | "ratings";
  disabled?: boolean;
  onChange: (next: LandscapeLook) => void;
};

export function LandscapeControls({ look, layer, disabled, onChange }: Props) {
  const choice = (
    key: string,
    label: string,
    value: string,
    options: Array<{ value: string; label: string }>,
    change: (value: string) => Partial<LandscapeLook>,
  ) => (
    <div className="space-y-1.5">
      <label htmlFor={`landscape-${key}`} className="block text-[11px] font-medium text-fg-muted">
        {label}
      </label>
      <SearchSelect
        id={`landscape-${key}`}
        ariaLabel={label}
        className="w-full"
        disabled={disabled}
        value={value}
        options={options}
        onChange={(value) => onChange({ ...look, ...change(value) })}
        {...searchSelectLabels()}
      />
    </div>
  );

  const select = <K extends "shade" | "detailsAlign">(
    key: K,
    label: string,
    fallback: NonNullable<LandscapeLook[K]>,
    options: Array<{ value: NonNullable<LandscapeLook[K]>; label: string }>,
  ) => choice(key, label, look[key] ?? fallback, options, (value) => ({ [key]: value }));

  const percent = (
    key:
      "shadeReach" | "tintChroma" | "badgeScale" | "badgeLabelScale" | "logoScale" | "detailsScale",
    label: string,
    fallback: number,
    min: number,
    max: number,
  ) => (
    <ScrubNumber
      label={label}
      value={Math.round((look[key] ?? fallback) * 100)}
      min={min}
      max={max}
      unit="%"
      disabled={disabled}
      onChange={(value) => onChange({ ...look, [key]: value / 100 })}
    />
  );

  switch (layer) {
    case "landscape-shade":
      return (
        <>
          {select("shade", t("Bottom shade"), "off", [
            { value: "off", label: t("None") },
            { value: "black", label: t("Black") },
            { value: "colored", label: t("Poster tint") },
          ])}
          {look.shade &&
            look.shade !== "off" &&
            percent("shadeReach", t("Shade height"), 0.45, 5, 100)}
          {look.shade === "colored" && percent("tintChroma", t("Tint saturation"), 1, 10, 200)}
        </>
      );
    case "ribbon":
      return (
        <>
          {choice(
            "badgeAnchor",
            t("Badge anchor"),
            look.badgeByLogo ? "logo" : (look.badgeAnchor ?? "top-left"),
            [
              { value: "top-left", label: t("Top left") },
              { value: "top-right", label: t("Top right") },
              { value: "bottom-left", label: t("Bottom left") },
              { value: "bottom-right", label: t("Bottom right") },
              { value: "logo", label: t("Beside the logo") },
            ],
            (value) =>
              value === "logo"
                ? { badgeByLogo: true }
                : { badgeByLogo: undefined, badgeAnchor: value as LandscapeLook["badgeAnchor"] },
          )}
          {percent("badgeScale", t("Badge scale"), 1, 25, 300)}
          {percent("badgeLabelScale", t("Badge label scale"), 1, 50, 200)}
        </>
      );
    case "logo":
      return (
        <>
          {choice(
            "logoAnchor",
            t("Logo anchor"),
            `${look.logoTop ? "top-" : ""}${look.logoAnchor ?? "left"}`,
            [
              { value: "left", label: t("Left") },
              { value: "center", label: t("Center") },
              { value: "right", label: t("Right") },
              { value: "top-left", label: t("Top left") },
              { value: "top-center", label: t("Top center") },
              { value: "top-right", label: t("Top right") },
            ],
            (value) => ({
              logoAnchor: value.replace("top-", "") as LandscapeLook["logoAnchor"],
              logoTop: value.startsWith("top-") || undefined,
            }),
          )}
          {percent("logoScale", t("Logo size"), 1, 50, 200)}
        </>
      );
    case "ratings":
      return (
        <>
          {select("detailsAlign", t("Details alignment"), "", [
            { value: "", label: t("Auto") },
            { value: "left", label: t("Left") },
            { value: "center", label: t("Center") },
            { value: "right", label: t("Right") },
          ])}
          {percent("detailsScale", t("Details scale"), 1, 25, 200)}
        </>
      );
  }
}
