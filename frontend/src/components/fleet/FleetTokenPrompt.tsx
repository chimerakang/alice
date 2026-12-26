import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { KeyRound } from "lucide-react";
import { useFleetAuthStore } from "@/stores/fleetAuthStore";

/**
 * Asks for the API token as soon as a page with commands opens, when this
 * browser has none or a wrong one, rather than after the owner has already
 * pressed a button and confirmed. Shows nothing otherwise.
 */
export default function FleetTokenPrompt({ className = "" }: { className?: string }) {
  const { t } = useTranslation();
  const { auth, checking, check, save } = useFleetAuthStore();
  const [token, setToken] = useState("");

  useEffect(() => {
    if (auth === "unknown") void check();
  }, [auth, check]);

  if (auth !== "needed" && auth !== "wrong") return null;

  return (
    <form
      className={`flex flex-wrap items-center gap-2 rounded-lg border border-warning/40 bg-warning/5 px-4 py-3 ${className}`}
      data-testid="fleet-token-prompt"
      onSubmit={(e) => {
        e.preventDefault();
        if (token.trim()) void save(token);
      }}
    >
      <p className="flex w-full items-start gap-2 text-sm text-warning">
        <KeyRound className="mt-0.5 h-4 w-4 shrink-0" />
        <span>{auth === "wrong" ? t("fleet.token.wrong") : t("fleet.token.needed")}</span>
      </p>
      <input
        type="password"
        value={token}
        onChange={(e) => setToken(e.target.value)}
        placeholder={t("fleet.token.placeholder")}
        autoComplete="off"
        className="flex-1 min-w-[12rem] rounded-md border border-gray-700 bg-black/40 px-2 py-1.5 text-sm text-gray-100 focus:border-primary/50 focus:outline-none"
      />
      <button
        type="submit"
        disabled={checking || !token.trim()}
        className="rounded-md border border-primary/40 bg-primary/10 px-3 py-1.5 text-sm text-primary hover:bg-primary/20 disabled:opacity-50"
      >
        {checking ? t("fleet.token.checking") : t("fleet.token.save")}
      </button>
    </form>
  );
}
