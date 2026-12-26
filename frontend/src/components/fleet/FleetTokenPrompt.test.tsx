import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it, vi } from "vitest";
import i18n from "@/i18n";

const state = vi.hoisted(() => ({ auth: "unknown" as string }));

vi.mock("@/stores/fleetAuthStore", () => ({
  useFleetAuthStore: () => ({ auth: state.auth, checking: false, check: async () => {}, save: async () => {} }),
}));

import FleetTokenPrompt from "./FleetTokenPrompt";

describe("FleetTokenPrompt", () => {
  it("stays out of the way when no token is needed or nothing is known", () => {
    for (const auth of ["unknown", "ok"]) {
      state.auth = auth;
      expect(renderToStaticMarkup(<FleetTokenPrompt />)).toBe("");
    }
  });

  it("asks for the token on arrival, and says when the stored one is wrong", () => {
    state.auth = "needed";
    const needed = renderToStaticMarkup(<FleetTokenPrompt />);
    expect(needed).toContain("fleet-token-prompt");
    expect(needed).toContain(i18n.t("fleet.token.needed"));

    state.auth = "wrong";
    const wrong = renderToStaticMarkup(<FleetTokenPrompt />);
    expect(wrong).toContain(i18n.t("fleet.token.wrong"));
    expect(wrong).not.toContain(i18n.t("fleet.token.needed"));
  });
});
