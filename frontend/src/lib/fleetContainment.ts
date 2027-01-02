import type { FleetExternalAction } from "@/types/fleet";

/** The actions the owner may still run, among those ticked. */
export function runnableSelection(actions: FleetExternalAction[], selected: ReadonlySet<string>): string[] {
  return actions.filter((a) => a.executable && !a.ok && selected.has(a.id)).map((a) => a.id);
}
