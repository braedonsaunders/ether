import { render } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { InstalledPluginDrawer } from "../pages/plugins/InstalledPluginDrawer";

export function renderPluginDrawer(pluginId: string) {
  render(
    <MemoryRouter>
      <InstalledPluginDrawer
        pluginId={pluginId}
        onClose={() => {}}
        onChanged={() => {}}
        onRemoved={() => {}}
      />
    </MemoryRouter>,
  );
}
