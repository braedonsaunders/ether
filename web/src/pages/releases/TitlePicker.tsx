import { Select } from "@braedonsaunders/appkit-ui";
import { useId, useState } from "react";
import { ErrorPanel } from "../../components/feedback";
import { Field } from "../../components/fields";
import { TitleSearch } from "../../components/pickers";
import { t } from "../../i18n";
import type { TitleCard } from "../../lib/contract";
import { useAsync } from "../../lib/hooks";
import { releaseConsole, type ChildTitle } from "../../lib/releases";

const pad = (n: number | undefined) => String(n ?? 0).padStart(2, "0");

/** Pick a movie, or a show then a season then an episode. */
export function TitlePicker({
  onPick,
}: {
  onPick: (key: string, name: string, media?: "movie" | "tv") => void;
}) {
  const id = useId();
  const [show, setShow] = useState<TitleCard | null>(null);
  const [season, setSeason] = useState("");
  const seasons = useAsync(
    (signal) => (show ? releaseConsole.children(show.key, signal) : Promise.resolve([])),
    [show?.key],
  );
  const episodes = useAsync(
    (signal) => (season ? releaseConsole.children(season, signal) : Promise.resolve([])),
    [season],
  );
  const seasonList = (seasons.data ?? []).filter((s) => s.type !== "episode");
  const episodeList = episodes.data ?? [];

  return (
    <div className="space-y-3">
      <TitleSearch
        placeholder={t("Find a movie or show…")}
        onPick={(title) => {
          if (title.type === "show") {
            setShow(title);
            setSeason("");
            return;
          }
          setShow(null);
          onPick(title.key, title.year ? `${title.title} (${title.year})` : title.title, "movie");
        }}
      />
      {show ? (
        <div className="flex flex-wrap items-end gap-3" role="group" aria-label={t("Episode")}>
          <p className="w-full text-sm font-medium text-fg">{show.title}</p>
          <Field label={t("Season")} htmlFor={`${id}-season`} className="w-full sm:w-48">
            <Select
              id={`${id}-season`}
              aria-label={t("Season")}
              value={season}
              onChange={(e) => setSeason(e.target.value)}
              disabled={!seasons.data}
            >
              <option value="">{seasons.data ? t("Choose a season") : t("Loading…")}</option>
              {seasonList.map((s: ChildTitle) => (
                <option key={s.key} value={s.key}>
                  {s.title || t("Season {n}", { n: s.season ?? 0 })}
                </option>
              ))}
            </Select>
          </Field>
          <Field
            label={t("Episode")}
            htmlFor={`${id}-episode`}
            className="w-full sm:w-auto sm:min-w-64 sm:flex-1"
          >
            <Select
              id={`${id}-episode`}
              aria-label={t("Episode")}
              value=""
              disabled={!season || !episodes.data}
              onChange={(e) => {
                const ep = episodeList.find((x) => x.key === e.target.value);
                if (ep)
                  onPick(
                    ep.key,
                    `${show.title} S${pad(ep.season)}E${pad(ep.episode)}${ep.title ? ` · ${ep.title}` : ""}`,
                    "tv",
                  );
              }}
            >
              <option value="">{t("Choose an episode")}</option>
              {episodeList.map((ep) => (
                <option key={ep.key} value={ep.key}>
                  {ep.pinned
                    ? t("{episode} (pinned)", { episode: `E${pad(ep.episode)} ${ep.title}` })
                    : `E${pad(ep.episode)} ${ep.title}`}
                </option>
              ))}
            </Select>
          </Field>
          {seasons.error ? <ErrorPanel error={seasons.error} className="w-full" /> : null}
          {episodes.error ? <ErrorPanel error={episodes.error} className="w-full" /> : null}
        </div>
      ) : null}
    </div>
  );
}
