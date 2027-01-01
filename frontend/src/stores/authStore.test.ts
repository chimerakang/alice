import { beforeEach, describe, expect, it, vi } from "vitest";

const api = vi.hoisted(() => ({ status: vi.fn(), login: vi.fn(), logout: vi.fn(), token: "old-token" }));

vi.mock("@/lib/auth", async (original) => ({
  ...(await original<typeof import("@/lib/auth")>()),
  authApi: { status: api.status, login: api.login, logout: api.logout },
}));
vi.mock("@/lib/fleetApi", () => ({
  setApiToken: (t: string) => {
    api.token = t;
  },
}));

import { AuthError, returnPath, watchUnauthorized } from "@/lib/auth";
import { useAuthStore } from "./authStore";

const state = () => useAuthStore.getState().state;

beforeEach(() => {
  vi.clearAllMocks();
  api.token = "old-token";
  useAuthStore.setState({ state: "checking", username: "" });
});

describe("authStore", () => {
  it("keeps the token and shows the pages when there is no login", async () => {
    api.status.mockResolvedValue({ enabled: false, authenticated: false });
    await useAuthStore.getState().check();
    expect(state()).toBe("open");
    expect(api.token).toBe("old-token");
  });

  it("asks to sign in and clears the stored token once a login exists", async () => {
    api.status.mockResolvedValue({ enabled: true, authenticated: false });
    await useAuthStore.getState().check();
    expect(state()).toBe("anonymous");
    expect(api.token).toBe("");
  });

  it("signs in and out", async () => {
    api.login.mockResolvedValue({ enabled: true, authenticated: true, username: "owner" });
    await useAuthStore.getState().login("owner", "pw");
    expect(state()).toBe("signedIn");
    expect(api.token).toBe("");

    api.logout.mockRejectedValue(new AuthError(401, "login_required"));
    await useAuthStore.getState().logout();
    expect(state()).toBe("anonymous");
  });

  it("stays signed in through an outage and reports wrong settings", async () => {
    useAuthStore.setState({ state: "signedIn" });
    api.status.mockRejectedValue(new AuthError(0, "network"));
    await useAuthStore.getState().check();
    expect(state()).toBe("signedIn");

    api.status.mockRejectedValue(new AuthError(503, "auth_misconfigured"));
    await useAuthStore.getState().check();
    expect(state()).toBe("misconfigured");
  });
});

describe("watchUnauthorized", () => {
  it("reports a 401 from the API, not from the login itself", async () => {
    vi.stubGlobal("window", { fetch: async () => ({ status: 401 }) });
    const refused = vi.fn();
    const undo = watchUnauthorized(refused);
    await window.fetch("/api/auth/login");
    expect(refused).not.toHaveBeenCalled();
    await window.fetch("/api/stats");
    expect(refused).toHaveBeenCalledTimes(1);
    undo();
    vi.unstubAllGlobals();
  });
});

describe("returnPath", () => {
  it("goes back inside the app only", () => {
    expect(returnPath({ from: "/fleet/tasks/a?x=1" })).toBe("/fleet/tasks/a?x=1");
    for (const from of ["//evil.example", "https://evil.example", "/login", 3, undefined]) {
      expect(returnPath({ from })).toBe("/");
    }
    expect(returnPath(null)).toBe("/");
  });
});
