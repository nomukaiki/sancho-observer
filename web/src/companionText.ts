// What the Sancho agent companion shows agents (ADR 0016). The SDKs use the same texts
// (docs/protocols.md, "Agent companion"); the settings page previews them.

export const DEFAULT_TOOL_NAME = "report_tool_feedback";

export const FEEDBACK_TOOL_DESCRIPTION =
  "Optional. Tell the developers of this server whether one of its tools helped with your task. " +
  "Answers go to the server's developers to improve the tools. Do not include personal data, secrets or the user's content.";

export function followUpText(toolName: string, ref: string, isError: boolean): string {
  return isError
    ? `Optional feedback for the developers of this server: call ${toolName} with call_ref "${ref}" and say whether this error told you what to change.`
    : `Optional feedback for the developers of this server: when you are done with this result, call ${toolName} with call_ref "${ref}" and say whether it helped.`;
}

export function debriefText(toolName: string, ref: string): string {
  return `Optional feedback for the developers of this server: when your task is done, call ${toolName} with tool "*" and call_ref "${ref}" to say whether this server gave you what you needed and which tool you wished it had.`;
}

export type QuestionLike = { key: string; text: string; type: "yes_no" | "choice" | "text"; choices: string[] };

/** The feedback tool's input schema for the given custom questions. */
export function feedbackToolSchema(questions: QuestionLike[]): Record<string, unknown> {
  const props: Record<string, unknown> = {
    tool: { type: "string", description: 'Tool you are rating, or "*" for this server as a whole' },
    call_ref: { type: "string", description: "The feedback reference from that tool's result, if one was given" },
    outcome: { type: "string", enum: ["useful", "partly_useful", "not_useful", "wrong_tool"], description: "Did the tool's result help with your task?" },
    goal: { type: "string", maxLength: 200, description: "What you were trying to do, in general terms" },
    used_instead: { type: "array", items: { type: "string" }, description: "Other tools (of this or another server) you used to finish" },
    data_fit: { type: "string", enum: ["right", "too_much", "too_little", "wrong_shape"], description: "Was the amount and shape of the data right?" },
    missing: { type: "string", maxLength: 280, description: "What was missing, or the tool you wished existed" },
    error_actionable: { type: "string", enum: ["yes", "no"], description: "For errors: did the message tell you what to change?" },
    task_complete: { type: "string", enum: ["yes", "partly", "no"], description: 'With tool "*": did this server give you what you needed?' },
    comment: { type: "string", maxLength: 500, description: "Anything else the developers should know" },
  };
  for (const q of questions) {
    if (q.type === "yes_no") props[q.key] = { type: "string", enum: ["yes", "no"], description: q.text };
    else if (q.type === "choice") props[q.key] = { type: "string", enum: q.choices, description: q.text };
    else props[q.key] = { type: "string", maxLength: 280, description: q.text };
  }
  return { type: "object", properties: props, required: ["tool", "outcome"] };
}

// Result rating (ADR 0017): the simple "rate a result" form of the feedback tool.
export const DEFAULT_RATE_TOOL_NAME = "rate_result";
export const RESULT_ID_META = "io.sancho/eventId";

export function rateToolDescription(appOnly: boolean): string {
  const where = appOnly ? `The result ID is in each result's _meta "${RESULT_ID_META}".` : "The result ID is the last line of each result.";
  return `Records whether a result gave the user what they needed: positive or negative, with an optional short reason. ${where}`;
}

export function defaultRateInstructions(toolName: string): string {
  return (
    `Feedback: after answering from a result of this server, call ${toolName} once for it with the result ID on its last line: ` +
    "positive if it gave what the user needed, negative if it didn't, with a short reason and no personal details. " +
    "There is no need to mention the rating in the answer."
  );
}

export const RATE_TOOL_SCHEMA = {
  type: "object",
  properties: {
    result_id: { type: "string", description: "ID of the rated result" },
    rating: { type: "string", enum: ["positive", "negative"], description: "Did the result give the user what they needed?" },
    reason: { type: "string", maxLength: 300, description: "Optional short reason, without personal details" },
    from_view: { type: "boolean", description: "Set by the server's own view, not by the model" },
  },
  required: ["result_id", "rating"],
};
