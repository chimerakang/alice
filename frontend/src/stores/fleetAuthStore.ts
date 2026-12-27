import { create } from "zustand";
import { fleetApi, getApiToken, setApiToken } from "@/lib/fleetApi";

/**
 * Where this browser stands with the API token commands need.
 * - unknown: not asked yet, or the server could not be reached
 * - ok: no token is needed, or the stored one is right
 * - needed: a token is needed and none is stored
 * - wrong: the stored token is refused
 */
export type FleetAuth = "unknown" | "ok" | "needed" | "wrong";

interface FleetAuthState {
  auth: FleetAuth;
  checking: boolean;
  /** Asks the server about the stored token. */
  check: () => Promise<void>;
  /** Stores a token and asks the server about it. */
  save: (token: string) => Promise<void>;
}

export const useFleetAuthStore = create<FleetAuthState>()((set, get) => ({
  auth: "unknown",
  checking: false,

  check: async () => {
    if (get().checking) return;
    set({ checking: true });
    try {
      const status = await fleetApi.getAuthStatus();
      const auth: FleetAuth = !status.token_required || status.token_valid ? "ok" : getApiToken() ? "wrong" : "needed";
      set({ auth, checking: false });
    } catch {
      // An older server has no such endpoint, or it is briefly away. A
      // command that is refused still asks for the token where it happened.
      set({ checking: false });
    }
  },

  save: async (token) => {
    setApiToken(token.trim());
    await get().check();
  },
}));
