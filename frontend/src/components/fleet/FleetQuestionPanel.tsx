import { useId, useState } from "react";
import { clsx } from "clsx";
import { useTranslation } from "react-i18next";
import { unansweredQuestion } from "@/lib/fleetQuestion";
import type { FleetAnswer, FleetQuestion } from "@/types/fleet";

interface Props {
  question: FleetQuestion;
  busy: boolean;
  /** Sends one answer per question, with a note on all of them. */
  onSend: (answers: FleetAnswer[], note: string) => void;
}

/**
 * An agent's question with options. Its text comes from the agent, so it is
 * only ever rendered as plain text, and choosing leads to a reply and to no
 * other command. A single question sends as soon as an option is pressed;
 * several are answered first and sent together, as on Telegram.
 */
export default function FleetQuestionPanel({ question, busy, onSend }: Props) {
  const { t } = useTranslation();
  const titleId = useId();
  const [answers, setAnswers] = useState<FleetAnswer[]>(() => question.items.map(() => ({ option: 0, text: "" })));
  const [note, setNote] = useState("");
  const single = question.items.length === 1;
  const missing = unansweredQuestion(answers, note);

  function update(index: number, change: Partial<FleetAnswer>): FleetAnswer[] {
    const next = answers.map((a, i) => (i === index ? { ...a, ...change } : a));
    setAnswers(next);
    return next;
  }

  function pick(index: number, option: number) {
    if (single) {
      onSend(update(index, { option }), "");
      return;
    }
    // The chosen option pressed again is a change of mind.
    update(index, { option: answers[index].option === option ? 0 : option });
  }

  const field =
    "w-full rounded-md border border-gray-700 bg-black/40 p-2 text-sm text-gray-100 placeholder:text-gray-600 focus:border-primary/50 focus:outline-none";

  return (
    <section
      className="space-y-4 rounded-md border border-dashed border-primary/40 bg-primary/5 p-4"
      aria-labelledby={titleId}
      data-testid="fleet-question"
    >
      <div>
        <h3 id={titleId} className="text-sm font-semibold text-primary">{t("fleet.question.title")}</h3>
        <p className="text-xs text-gray-400">{t("fleet.question.from_agent")}</p>
      </div>
      {question.items.map((item, i) => (
        <fieldset key={i} className="space-y-2" disabled={busy}>
          <legend className="text-sm text-gray-100 break-words">
            {!single && `${i + 1}. `}
            {item.question}
          </legend>
          {item.options.map((option, j) => {
            const chosen = answers[i].option === j + 1;
            return (
              <button
                key={j}
                type="button"
                aria-pressed={chosen}
                onClick={() => pick(i, j + 1)}
                data-option={`${i + 1}.${j + 1}`}
                className={clsx(
                  "block w-full rounded-md border px-3 py-2 text-left text-sm transition-colors disabled:opacity-50",
                  chosen ? "border-primary bg-primary/20 text-white" : "border-gray-700 bg-black/20 text-gray-200 hover:border-primary/50",
                )}
              >
                <span className="font-medium break-words">
                  {String.fromCharCode(65 + j)}. {option.label}
                </span>
                {option.recommended && (
                  <span className="ml-2 rounded border border-primary/40 px-1.5 py-0.5 text-xs text-primary">
                    {t("fleet.question.recommended")}
                  </span>
                )}
                {option.description && <span className="mt-0.5 block text-xs text-gray-400 break-words">{option.description}</span>}
              </button>
            );
          })}
          <textarea
            value={answers[i].text}
            onChange={(e) => update(i, { text: e.target.value })}
            rows={1}
            aria-label={t("fleet.question.text_label", { n: i + 1 })}
            placeholder={t(item.options.length > 0 ? "fleet.question.text_placeholder" : "fleet.question.text_placeholder_open")}
            className={field}
          />
        </fieldset>
      ))}
      {!single && (
        <textarea
          value={note}
          onChange={(e) => setNote(e.target.value)}
          disabled={busy}
          rows={1}
          aria-label={t("fleet.question.note_placeholder")}
          placeholder={t("fleet.question.note_placeholder")}
          className={field}
        />
      )}
      <div className="flex flex-wrap items-center gap-3">
        <button
          type="button"
          disabled={busy || missing !== null}
          onClick={() => onSend(answers, note.trim())}
          data-testid="fleet-question-send"
          className="rounded-md border border-primary/30 bg-primary/15 px-3 py-1.5 text-sm font-medium text-primary hover:bg-primary/25 disabled:opacity-50"
        >
          {t("fleet.question.send")}
        </button>
        <p className="text-xs text-gray-500">
          {single
            ? t("fleet.question.hint_one")
            : missing !== null
              ? t("fleet.question.missing", { n: missing })
              : t("fleet.question.ready")}
        </p>
      </div>
    </section>
  );
}
