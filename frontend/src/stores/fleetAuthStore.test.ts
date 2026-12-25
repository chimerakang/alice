import { beforeEach, describe, expect, it, vi } from "vitest";

const api = vi.hoisted(() => ({ getAuthStatus: vi.fn(), token: "" }));

vi.mock("@/lib/fleetApi", () => ({
  fleetApi: { getAuthStatus: api.getAuthStatus },
  getApiToken: () => api.token,
  setApiToken: (t: string) => {
    api.token = t;
  },
}));

import { useFleetAuthStore } from "./fleetAuthStore";

beforeEach(() => {
  vi.clearAllMocks();
  api.token = "";
  useFleetAuthStore.setState({ auth: "unknown", checking: false });
});

describe("fleetAuthStore", () => {
  it("needs nothing when the server has no token set", async () => {
    api.getAuthStatus.mockResolvedValue({ token_required: false, token_valid: true });
    await useFleetAuthStore.getState().check();
    expect(useFleetAuthStore.getState().auth).toBe("ok");
  });

  it("tells a missing token from a wrong one", async () => {
    api.getAuthStatus.mockResolvedValue({ token_required: true, token_valid: false });
    await useFleetAuthStore.getState().check();
    expect(useFleetAuthStore.getState().auth).toBe("needed");

    api.token = "stale";
    await useFleetAuthStore.getState().check();
    expect(useFleetAuthStore.getState().auth).toBe("wrong");
  });

  it("stores a new token trimmed and checks it", async () => {
    api.getAuthStatus.mockResolvedValue({ token_required: true, token_valid: true });
    await useFleetAuthStore.getState().save("  secret \n");
    expect(api.token).toBe("secret");
    expect(useFleetAuthStore.getState().auth).toBe("ok");
  });

  it("asks for nothing when the server cannot say", async () => {
    api.getAuthStatus.mockRejectedValue(new Error("HTTP 404"));
    await useFleetAuthStore.getState().check();
    expect(useFleetAuthStore.getState().auth).toBe("unknown");
    expect(useFleetAuthStore.getState().checking).toBe(false);
  });
});
