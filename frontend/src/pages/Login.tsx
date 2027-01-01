import { useState, type FormEvent } from "react";
import { useTranslation } from "react-i18next";
import { AuthError } from "@/lib/auth";
import { useAuthStore } from "@/stores/authStore";
import { useLanguageStore } from "@/stores/languageStore";

const field =
  "w-full rounded-md border border-gray-700 bg-black/40 px-3 py-2 text-sm text-gray-100 focus:border-primary/50 focus:outline-none";

export default function Login() {
  const { t } = useTranslation();
  const login = useAuthStore((s) => s.login);
  // Only the browser's own preference: saving it on the server needs a login.
  const { language, setLanguage, availableLanguages } = useLanguageStore();
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [busy, setBusy] = useState(false);
  const [failure, setFailure] = useState<AuthError | null>(null);

  async function submit(e: FormEvent) {
    e.preventDefault();
    setBusy(true);
    setFailure(null);
    try {
      await login(username, password);
    } catch (err) {
      setFailure(err instanceof AuthError ? err : new AuthError(0, "error"));
      setPassword("");
      setBusy(false);
    }
  }

  return (
    <div className="min-h-screen flex items-center justify-center p-4">
      <form onSubmit={(e) => void submit(e)} className="w-full max-w-sm space-y-4 rounded-lg border border-gray-800 bg-black/40 p-6">
        <h1 className="text-lg font-bold text-white">
          Alice<span className="text-primary ml-1.5 text-sm font-normal">Monitor</span>
        </h1>
        <p className="text-sm text-gray-400">{t("auth.title")}</p>
        <label className="block space-y-1 text-xs text-gray-400">
          <span>{t("auth.username")}</span>
          <input className={field} value={username} onChange={(e) => setUsername(e.target.value)} autoComplete="username" autoFocus required />
        </label>
        <label className="block space-y-1 text-xs text-gray-400">
          <span>{t("auth.password")}</span>
          <input className={field} type="password" value={password} onChange={(e) => setPassword(e.target.value)} autoComplete="current-password" required />
        </label>
        {failure && (
          <p role="alert" className="text-xs text-error">
            {failureText(t, failure)}
          </p>
        )}
        <button
          type="submit"
          disabled={busy}
          className="w-full rounded-md border border-primary/40 bg-primary/10 px-3 py-2 text-sm text-primary hover:bg-primary/20 disabled:opacity-50"
        >
          {busy ? t("auth.signing_in") : t("auth.sign_in")}
        </button>
        <div className="flex justify-center gap-3">
          {availableLanguages.map((lang) => (
            <button
              key={lang.code}
              type="button"
              onClick={() => setLanguage(lang.code)}
              className={language === lang.code ? "text-xs text-primary" : "text-xs text-gray-500 hover:text-gray-300"}
            >
              {lang.name}
            </button>
          ))}
        </div>
      </form>
    </div>
  );
}

function failureText(t: (key: string, values?: Record<string, unknown>) => string, err: AuthError): string {
  switch (err.code) {
    case "invalid_credentials":
      return t("auth.error_credentials");
    case "too_many_attempts":
      return t("auth.error_locked", { minutes: Math.max(1, Math.ceil(err.retryAfter / 60)) });
    case "cross_origin":
      return t("auth.error_origin");
    default:
      return t("auth.error_other");
  }
}
