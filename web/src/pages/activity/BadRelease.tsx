import { Button, Dialog, toast } from "@braedonsaunders/appkit-ui";
import { Ban } from "lucide-react";
import { useState } from "react";
import { Link } from "react-router-dom";
import { useAppOptional } from "../../app-context";
import { t, tx } from "../../i18n";
import { releaseConsole } from "../../lib/releases";

export function BadRelease({
  titleKey,
  releaseId,
  releaseName,
}: {
  titleKey: string;
  releaseId: string;
  releaseName?: string;
}) {
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState(false);
  const role = useAppOptional()?.boot.admins?.role;
  if (role && !role.fullAccess && !role.permissions.includes("sources.manage")) return null;

  async function block(titleOnly: boolean) {
    setBusy(true);
    try {
      if (titleOnly) {
        await releaseConsole.setTitleBlock(titleKey, {
          releaseId,
          name: releaseName,
          blocked: true,
        });
      } else {
        await releaseConsole.blockBadRelease({ key: titleKey, releaseId, name: releaseName });
      }
      setOpen(false);
      toast.success(t("Release blocked"));
    } catch {
      toast.error(t("That didn't work"));
    } finally {
      setBusy(false);
    }
  }

  return (
    <span onClick={(event) => event.stopPropagation()}>
      <Button
        size="sm"
        variant="outline"
        className="whitespace-nowrap border-danger/40 bg-danger/10 font-medium text-danger hover:border-danger/60 hover:bg-danger/20"
        onClick={() => setOpen(true)}
      >
        <Ban size={14} aria-hidden /> {t("Bad release")}
      </Button>
      <Dialog
        open={open}
        onClose={() => {
          if (!busy) setOpen(false);
        }}
        title={t("Block this release?")}
        footer={
          <div className="flex flex-wrap justify-end gap-2">
            <Button variant="ghost" disabled={busy} onClick={() => setOpen(false)}>
              {t("Cancel")}
            </Button>
            <Button variant="outline" disabled={busy} onClick={() => void block(true)}>
              {t("Block for this title")}
            </Button>
            <Button disabled={busy} onClick={() => void block(false)}>
              {t("Block release")}
            </Button>
          </div>
        }
      >
        <div className="space-y-3 text-sm">
          <p>
            {t(
              "Use this when this copy is wrong: the wrong show or episode, broken video or audio, or poor quality. Ether stops using it and picks another copy.",
            )}
          </p>
          <ul className="list-disc space-y-1 pl-5">
            <li>
              <strong>{t("Block for this title")}</strong>:{" "}
              {t("skip this copy only for this title.")}
            </li>
            <li>
              <strong>{t("Block release")}</strong>:{" "}
              {t("skip it everywhere, switch anyone watching it now, and clear its saved video.")}
            </li>
          </ul>
          <p className="text-fg-muted">
            {tx(
              "To unblock it later, open {link}. A block for this title only is undone from the title's Availability tab.",
              {
                link: (
                  <Link
                    to="/releases/blocklist"
                    className="font-medium text-primary underline"
                    onClick={() => setOpen(false)}
                  >
                    {t("Releases → Blocklist")}
                  </Link>
                ),
              },
            )}
          </p>
        </div>
      </Dialog>
    </span>
  );
}
