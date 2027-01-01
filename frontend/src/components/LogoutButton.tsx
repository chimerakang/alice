import { useState } from "react";
import { useTranslation } from "react-i18next";
import { LogOut } from "lucide-react";
import { useAuthStore } from "@/stores/authStore";

/** A full load, so nothing read while signed in stays in memory. */
const toLoginPage = () => window.location.assign("/login");

export default function LogoutButton({ onSignedOut = toLoginPage }: { onSignedOut?: () => void }) {
  const { t } = useTranslation();
  const username = useAuthStore((s) => s.username);
  const logout = useAuthStore((s) => s.logout);
  const [busy, setBusy] = useState(false);
  const [failed, setFailed] = useState(false);

  async function signOut() {
    setBusy(true);
    setFailed(false);
    try {
      await logout();
    } catch {
      // The session is still good: stay on the page and say so.
      setFailed(true);
      setBusy(false);
      return;
    }
    onSignedOut();
  }

  return (
    <>
      <button
        type="button"
        disabled={busy}
        onClick={() => void signOut()}
        className="flex w-full items-center gap-2 rounded-lg px-3 py-2 text-sm text-gray-400 hover:bg-white/5 hover:text-gray-200 disabled:opacity-50"
        data-testid="logout"
      >
        <LogOut className="w-4 h-4" />
        <span className="flex-1 text-left">{t("auth.sign_out")}</span>
        <span className="truncate text-xs text-gray-600">{username}</span>
      </button>
      {failed && (
        <p role="alert" className="px-3 text-xs text-error">
          {t("auth.sign_out_failed")}
        </p>
      )}
    </>
  );
}
