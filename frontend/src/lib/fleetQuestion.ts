import type { FleetAnswer } from "@/types/fleet";

/** The first question, counted from 1, still without an answer, or null when the answers can be sent. */
export function unansweredQuestion(answers: FleetAnswer[], note: string): number | null {
  if (note.trim()) return null;
  const at = answers.findIndex((a) => !a.option && !a.text.trim());
  return at < 0 ? null : at + 1;
}
