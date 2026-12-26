import type { FleetVerification } from "@/types/fleet";

/** What an inbox card knows about its task's context, and how it got there. */
export type InboxContextState =
  | { phase: "loading" }
  | { phase: "failed"; error: string }
  | {
      phase: "ready";
      /** The last thing the agent said: its question, or its summary. */
      said: string;
      /** The failing checks of the latest round. */
      failed: FleetVerification[];
    };

/** Folds what was read about a task into what its inbox card shows. */
export function inboxContext(lastText: unknown, checks: FleetVerification[]): InboxContextState {
  const latest = checks.reduce((max, c) => Math.max(max, c.attempt), 0);
  return {
    phase: "ready",
    said: typeof lastText === "string" ? lastText.trim() : "",
    failed: checks.filter((c) => c.attempt === latest && !c.passed),
  };
}
