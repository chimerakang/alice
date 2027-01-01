// @vitest-environment jsdom

import { act } from "react";
import { createRoot } from "react-dom/client";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import i18n from "@/i18n";
import { AuthError, authApi } from "@/lib/auth";
import { useAuthStore } from "@/stores/authStore";
import LogoutButton from "./LogoutButton";

(globalThis as typeof globalThis & { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

beforeAll(async () => {
  await i18n.changeLanguage("zh-TW");
});
beforeEach(() => useAuthStore.setState({ state: "signedIn", username: "owner" }));
afterEach(() => vi.restoreAllMocks());

async function pressSignOut() {
  const container = document.createElement("div");
  const root = createRoot(container);
  const onSignedOut = vi.fn();
  await act(async () => root.render(<LogoutButton onSignedOut={onSignedOut} />));
  const button = container.querySelector<HTMLButtonElement>('[data-testid="logout"]')!;
  const press = () => act(async () => button.click());
  await press();
  return { container, button, press, onSignedOut, unmount: () => act(async () => root.unmount()) };
}

describe("LogoutButton", () => {
  it.each([
    ["a lost connection", new AuthError(0, "network")],
    ["a server error", new AuthError(500, "error")],
  ])("says it is still signed in after %s, and can be retried", async (_, failure) => {
    const logout = vi.spyOn(authApi, "logout").mockRejectedValue(failure);
    const view = await pressSignOut();

    expect(view.container.querySelector('[role="alert"]')?.textContent).toBe("登出失敗，你仍是登入狀態。請再試一次。");
    expect(view.onSignedOut).not.toHaveBeenCalled();
    expect(useAuthStore.getState().state).toBe("signedIn");
    expect(view.button.disabled).toBe(false);

    logout.mockResolvedValue({ enabled: true, authenticated: false });
    await view.press();
    expect(view.container.querySelector('[role="alert"]')).toBeNull();
    expect(view.onSignedOut).toHaveBeenCalledTimes(1);
    expect(useAuthStore.getState().state).toBe("anonymous");
    await view.unmount();
  });

  it("treats an already ended session as signed out", async () => {
    vi.spyOn(authApi, "logout").mockRejectedValue(new AuthError(401, "login_required"));
    const view = await pressSignOut();

    expect(view.container.querySelector('[role="alert"]')).toBeNull();
    expect(view.onSignedOut).toHaveBeenCalledTimes(1);
    expect(useAuthStore.getState().state).toBe("anonymous");
    await view.unmount();
  });

  it("has the message in English too", () => {
    expect(i18n.getFixedT("en")("auth.sign_out_failed")).toContain("still signed in");
  });
});
