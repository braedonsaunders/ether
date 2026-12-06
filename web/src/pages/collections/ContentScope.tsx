import { ChipGroup } from "../../components/fields";
import { t } from "../../i18n";
import type { CollectionSpec } from "../../lib/contract";
import { useAsync } from "../../lib/hooks";
import { librariesApi } from "../libraries/api";

export function useCollectionLibraries() {
  const { data } = useAsync((signal) => librariesApi.list(signal), []);
  return (data ?? []).flatMap((library) => {
    const mediaType = library.mediaType;
    if (library.source === "plugin" || (mediaType !== "movie" && mediaType !== "show")) {
      return [];
    }
    return [
      {
        value: library.source === "builtin" ? mediaType : `library:${library.id}`,
        label: library.name,
        mediaType,
        collectionId: library.collectionId,
      },
    ];
  });
}

export function scopeForType(type: string) {
  return type === "mixed" ? ["movie", "show"] : [type];
}

export function ContentScopePicker({
  spec,
  onChange,
}: {
  spec: Pick<CollectionSpec, "id" | "contentScope" | "mediaType">;
  onChange: (patch: Pick<CollectionSpec, "contentScope" | "mediaType">) => void;
}) {
  const libraries = useCollectionLibraries().filter(
    (library) => !library.collectionId || String(library.collectionId) !== spec.id,
  );
  const selected = spec.contentScope ?? scopeForType(spec.mediaType);
  return (
    <ChipGroup
      ariaLabel={t("Contains")}
      value={selected}
      options={[{ value: "all", label: t("All") }, ...libraries]}
      onChange={(next) => {
        const contentScope =
          next.length === 0 || next.at(-1) === "all" ? ["all"] : next.filter((v) => v !== "all");
        const types = new Set(
          libraries.filter((l) => contentScope.includes(l.value)).map((l) => l.mediaType),
        );
        const mediaType = types.size === 1 ? (types.has("movie") ? "movie" : "show") : "mixed";
        onChange({ contentScope, mediaType });
      }}
    />
  );
}
