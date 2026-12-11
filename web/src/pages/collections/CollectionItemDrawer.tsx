import { useState } from "react";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { t } from "../../i18n";
import type { TitleCard } from "../../lib/contract";
import { useAsync } from "../../lib/hooks";
import { librariesApi, type Library } from "../libraries/api";
import { PluginItemDrawer } from "../libraries/PluginItemDrawer";
import { TitleInspector } from "../libraries/browser/TitleInspector";
import { useCatalogWatchlist } from "../libraries/browser/useCatalogWatchlist";

export function CollectionItemDrawer({
  item,
  onClose,
  onLibraryChange,
}: {
  item: TitleCard;
  onClose: () => void;
  onLibraryChange: () => void;
}) {
  const libraries = useAsync(librariesApi.list, []);
  const [ref, setRef] = useState(item.itemRef);
  if (ref) {
    const [, pluginId, kindKey] = ref.split(":");
    const library = libraries.data?.find(
      (candidate) =>
        candidate.source === "plugin" &&
        candidate.pluginId === pluginId &&
        candidate.kindKey === kindKey,
    );
    if (library) {
      return (
        <PluginItemDrawer library={library} itemRef={ref} onClose={onClose} onOpenItem={setRef} />
      );
    }
    return (
      <Drawer open title={libraries.loading ? t("Item") : item.title} size="lg" onClose={onClose}>
        {libraries.loading ? (
          <LoadingRows />
        ) : (
          <ErrorPanel
            error={libraries.error ?? new Error(t("This item is currently unavailable."))}
            onRetry={libraries.reload}
          />
        )}
      </Drawer>
    );
  }

  const library = libraries.data?.find(
    (candidate) => candidate.source === "builtin" && candidate.mediaType === item.type,
  );
  return (
    <CollectionTitleInspector
      item={item}
      library={library}
      onClose={onClose}
      onLibraryChange={onLibraryChange}
    />
  );
}

function CollectionTitleInspector({
  item,
  library,
  onClose,
  onLibraryChange,
}: {
  item: TitleCard;
  library?: Library;
  onClose: () => void;
  onLibraryChange: () => void;
}) {
  const [titleKey, setTitleKey] = useState(item.key);
  const { watchButton, watchlistPicker } = useCatalogWatchlist([titleKey]);
  const source = library?.sources?.length === 1 ? library.sources[0] : undefined;
  return (
    <TitleInspector
      key={titleKey}
      titleKey={titleKey}
      arrSource={source?.startsWith("arr:") ? source.slice(4) : undefined}
      manualSeed={{ libraryId: item.type === "movie" ? library?.id : undefined }}
      onMatch={setTitleKey}
      onClose={onClose}
      onLibraryChange={onLibraryChange}
      watchlistAction={watchButton(titleKey)}
      watchlistViewers={watchlistPicker()}
    />
  );
}
