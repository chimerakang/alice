// Client for the dashboard login (/api/auth/*). The session is an HttpOnly
// cookie the browser sends by itself; nothing about it is kept here.

export interface AuthStatus {
  enabled: boolean;
  authenticated: boolean;
  username?: string;
}

export class AuthError extends Error {
  status: number;
  code: string;
  /** Seconds to wait after too many failed logins. */
  retryAfter: number;

  constructor(status: number, code: string, retryAfter = 0) {
    super(code);
    this.name = "AuthError";
    this.status = status;
    this.code = code;
    this.retryAfter = retryAfter;
  }
}

async function call<T>(url: string, init?: RequestInit): Promise<T> {
  let res: Response;
  try {
    res = await fetch(url, init);
  } catch {
    throw new AuthError(0, "network");
  }
  let body: unknown = null;
  try {
    body = await res.json();
  } catch {
    // A proxy answered, or a server older than the login.
  }
  if (!res.ok || body === null) {
    const code = (body as { code?: string } | null)?.code ?? "error";
    throw new AuthError(res.status, code, Number(res.headers.get("Retry-After")) || 0);
  }
  return body as T;
}

export const authApi = {
  status: () => call<AuthStatus>("/api/auth/status"),
  login: (username: string, password: string) =>
    call<AuthStatus>("/api/auth/login", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ username, password }),
    }),
  logout: () => call<AuthStatus>("/api/auth/logout", { method: "POST" }),
};

/**
 * Calls onRefused whenever the API answers 401, wherever the request came
 * from, so an ended session leads to the login page. Returns the undo.
 */
export function watchUnauthorized(onRefused: () => void): () => void {
  const original = window.fetch;
  window.fetch = async (input, init) => {
    const res = await original.call(window, input, init);
    const url = typeof input === "string" ? input : input instanceof URL ? input.pathname : input.url;
    if (res.status === 401 && url.startsWith("/api/") && !url.startsWith("/api/auth/")) onRefused();
    return res;
  };
  return () => {
    window.fetch = original;
  };
}

/** The page to return to after signing in, kept inside this app. */
export function returnPath(state: unknown): string {
  const from = (state as { from?: unknown } | null)?.from;
  const inside = typeof from === "string" && from.startsWith("/") && !from.startsWith("//") && !from.startsWith("/login");
  return inside ? from : "/";
}
