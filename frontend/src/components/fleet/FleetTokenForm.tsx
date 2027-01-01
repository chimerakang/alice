import { useState } from "react";
import { clsx } from "clsx";
import { useTranslation } from "react-i18next";
import { getApiToken, setApiToken } from "@/lib/fleetApi";
import { fleetButton as button, fleetInput as input } from "./fleetStyles";

/** Asks for the API token where a command was just refused for lack of one. */
export default function TokenForm({ onSaved }: { onSaved: () => void }) {
  const { t } = useTranslation();
  const [token, setToken] = useState(getApiToken());
  return (
    <form
      className="flex flex-wrap items-center gap-2"
      onSubmit={(e) => {
        e.preventDefault();
        setApiToken(token.trim());
        onSaved();
      }}
    >
      <input type="password" value={token} onChange={(e) => setToken(e.target.value)} placeholder={t("fleet.token.placeholder")} className={clsx(input, "flex-1 min-w-[12rem]")} />
      <button type="submit" className={button}>
        {t("fleet.token.save")}
      </button>
      <p className="w-full text-xs text-gray-500">{t("fleet.token.hint")}</p>
    </form>
  );
}
