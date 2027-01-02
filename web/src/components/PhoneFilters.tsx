import { Button, Select } from "@braedonsaunders/appkit-ui";
import { ArrowDown, ArrowUp } from "lucide-react";
import type { Dispatch, ReactNode, SetStateAction } from "react";
import { t } from "../i18n";
import { Drawer } from "./Drawer";
import type { PagedTableSort } from "./PagedTable";

export function PhoneFilters({
  open,
  onClose,
  active,
  onReset,
  resetLabel = t("Reset"),
  children,
}: {
  open: boolean;
  onClose: () => void;
  active: boolean;
  onReset: () => void;
  resetLabel?: string;
  children: ReactNode;
}) {
  return (
    <Drawer
      open={open}
      onClose={onClose}
      size="sm"
      title={t("Filters")}
      footer={
        <div className="flex items-center justify-between gap-2">
          {active ? (
            <Button size="sm" variant="ghost" onClick={onReset}>
              {resetLabel}
            </Button>
          ) : (
            <span />
          )}
          <Button size="sm" onClick={onClose}>
            {t("Done")}
          </Button>
        </div>
      }
    >
      {children}
    </Drawer>
  );
}

export function PhoneSort({
  sort,
  setSort,
  fallback,
  children,
}: {
  sort: PagedTableSort | null;
  setSort: Dispatch<SetStateAction<PagedTableSort | null>>;
  fallback?: PagedTableSort;
  children: ReactNode;
}) {
  const current = sort ?? fallback;
  function reverse() {
    setSort((prev) => {
      const value = prev ?? fallback;
      return value ? { key: value.key, dir: value.dir === "asc" ? "desc" : "asc" } : null;
    });
  }
  return (
    <div className="space-y-1.5">
      <span className="text-xs font-medium text-fg-muted">{t("Sort by")}</span>
      <div className="flex items-center gap-2">
        <Select
          aria-label={t("Sort by")}
          className="h-10 min-w-0 flex-1 text-sm"
          value={current?.key ?? ""}
          onChange={(e) => {
            const key = e.target.value;
            setSort(key ? { key, dir: current?.dir ?? "asc" } : null);
          }}
        >
          {children}
        </Select>
        {current ? (
          <Button
            type="button"
            variant="outline"
            size="icon"
            className="size-10 shrink-0"
            aria-label={t("Sort direction")}
            onClick={reverse}
          >
            {current.dir === "asc" ? <ArrowUp size={15} /> : <ArrowDown size={15} />}
          </Button>
        ) : null}
      </div>
    </div>
  );
}
