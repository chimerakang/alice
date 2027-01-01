import { create } from "zustand";
import { AuthError, authApi } from "@/lib/auth";
import { setApiToken } from "@/lib/fleetApi";

/**
 * - checking: not asked yet
 * - unknown: the server could not be asked; pages show their own errors
 * - open: no account is set up, so there is no login
 * - anonymous: a login is needed
 * - signedIn
 * - misconfigured: the login settings are wrong and the server serves nothing
 */
export type AuthState = "checking" | "unknown" | "open" | "anonymous" | "signedIn" | "misconfigured";

interface AuthStore {
  state: AuthState;
  username: string;
  check: () => Promise<void>;
  /** Rejects with an AuthError when the server refuses. */
  login: (username: string, password: string) => Promise<void>;
  logout: () => Promise<void>;
}

export const useAuthStore = create<AuthStore>()((set, get) => ({
  state: "checking",
  username: "",

  check: async () => {
    try {
      const status = await authApi.status();
      if (!status.enabled) {
        set({ state: "open", username: "" });
        return;
      }
      // The token a browser kept before the login existed has no use now.
      setApiToken("");
      set({ state: status.authenticated ? "signedIn" : "anonymous", username: status.username ?? "" });
    } catch (err) {
      if (err instanceof AuthError && err.code === "auth_misconfigured") set({ state: "misconfigured" });
      // Keep what is known through a short outage.
      else if (get().state === "checking") set({ state: "unknown" });
    }
  },

  login: async (username, password) => {
    const status = await authApi.login(username, password);
    setApiToken("");
    set({ state: "signedIn", username: status.username ?? username });
  },

  logout: async () => {
    try {
      await authApi.logout();
    } catch (err) {
      // 401: the session had already ended.
      if (!(err instanceof AuthError && err.status === 401)) throw err;
    }
    set({ state: "anonymous", username: "" });
  },
}));
