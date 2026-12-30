import { render, screen } from "@testing-library/react";
import { expect, it } from "vitest";
import { settingsIndex } from "../lib/settings-index";
import { searchSettings } from "../lib/setting-search";
import { TmdbCatalogueSettings } from "../pages/settings/TmdbCatalogueSettings";

function renderSettings(fromEnvironment: boolean) {
  render(
    <TmdbCatalogueSettings
      active={false}
      configured
      bundled={false}
      fromEnvironment={fromEnvironment}
      disabled={false}
      draft={{ tmdbKey: "" }}
      onChange={() => {}}
      errors={{}}
    />,
  );
}

it("locks the TMDB key input when ETHER_TMDB_API_KEY sets the key", () => {
  renderSettings(true);
  expect(screen.getByText(/Set by the ETHER_TMDB_API_KEY environment variable/)).toBeVisible();
  expect(screen.getByLabelText("TMDB API key")).toBeDisabled();
  expect(screen.getByRole("button", { name: /test/i })).toBeEnabled();
});

it("keeps the TMDB key editable without the environment variable", () => {
  renderSettings(false);
  expect(screen.queryByText(/ETHER_TMDB_API_KEY/)).toBeNull();
  expect(screen.getByLabelText("TMDB API key")).toBeEnabled();
});

it("explains the erotic film switch without promising complete filtering", () => {
  renderSettings(false);
  expect(screen.getByText("Include erotic films and shows")).toBeVisible();
  expect(screen.getByText(/Porn is never shown either way/)).toBeVisible();
});

it("finds the erotic film switch by its old name and TMDB terminology", () => {
  const hits = settingsIndex();
  for (const query of ["adult titles", "erotic", "softcore"]) {
    const result = searchSettings(query, hits, { isChanged: () => false });
    expect(result.map(({ hit }) => hit.key)).toContain("includeAdult");
  }
});
