/**
 * A pull request in words, beyond what its chip and panel say (the design
 * system's PrChip and PullRequestPanel): why it cannot be merged yet, and
 * what happened to it, as the task's activity tells it.
 *
 * Pure, so the words are tested without a browser. Its state is
 * `prDisplayState`'s (in @dude/domain), computed by the API as `display`.
 */

import type { PersistedEvent, PullRequest } from "@dude/domain";
import { prCheckDiagnostic, prCheckDiagnosticReason, prCheckFailed, reviewWords } from "@dude/domain";
import { plural } from "@dude/design-system";

const str = (v: unknown) => (typeof v === "string" ? v : "");

/** Why the Merge button is off, in a person's words; null when it is on. */
export function mergeBlockedBy(pr: PullRequest): string | null {
  if (pr.state !== "open") return pr.state === "draft" ? "It is a draft" : null;
  if (pr.display === "ready") return null;
  const why: string[] = [];
  const failing = pr.checks.filter(prCheckFailed).map((c) => c.name);
  const unreadable = prCheckDiagnostic(pr.checks);
  if (pr.checkState === "failing") why.push(failing.length ? `${failing.join(", ")} failing` : "checks failing");
  if (unreadable) why.push(prCheckDiagnosticReason(unreadable));
  else if (pr.checkState === "pending") why.push("checks pending");
  if (pr.review === "changes_requested") why.push("changes requested");
  if (pr.review === "pending") why.push("nobody has approved it");
  if (pr.mergeable === "conflicting") why.push("it conflicts with its base");
  if (pr.unresolvedThreads > 0) why.push(`${plural(pr.unresolvedThreads, "thread")} unresolved`);
  return why.length ? `Blocked: ${why.join(", ")}` : "Not ready to merge";
}

/**
 * Words with an identifier in them: plain text, and a branch or base that is
 * set in mono where it is shown (the design system's convention), never
 * Markdown in a string.
 */
export type Words = ReadonlyArray<string | { readonly mono: string }>;

/** Words as plain text: what is read aloud, filtered and tested. */
export const plainWords = (w: Words): string => w.map((p) => (typeof p === "string" ? p : p.mono)).join("");

/**
 * dude is resolving the pull request's conflicts now: its latest
 * integration line is the start, and the task is at work (an integration
 * is followed by review and test, then the task waits on its pull requests
 * again, back in review).
 */
export function resolvingConflicts(pr: Pick<PullRequest, "repositoryName" | "number">, events: ReadonlyArray<PersistedEvent>,
  taskStatus: string): boolean {
  if (taskStatus !== "running") return false;
  for (let i = events.length - 1; i >= 0; i--) {
    const e = events[i]!;
    const a = str(e.payload.action);
    if (e.eventType !== "pull_request.action" || !a.startsWith("integration-")) continue;
    if (e.payload.number !== pr.number || str(e.payload.repo) !== pr.repositoryName) continue;
    return a === "integration-started";
  }
  return false;
}

export interface PullRequestActivity {
  /** A GitHub login or a name, when a person did it; null for dude or GitHub. */
  who: string | null;
  /** Whose name to look up among the organization's people: an actor id. */
  actorId: string | null;
  text: string;
  /** The text with its branch or base marked, where it names one. */
  parts?: Words | undefined;
  quote?: string | undefined;
  /** dude did it: the caller puts his name first, and his face beside it. */
  byDude?: boolean | undefined;
}

/**
 * Why dude could not bring the base in, in a person's words, from the
 * escalation's or the activity line's cause; "" when it names none.
 */
export function integrationCause(cause: unknown): string {
  switch (cause) {
    case "still_conflicting":
      return "it merged the base in, and GitHub still finds a conflict";
    case "pair_attempted":
      return "it already tried this branch against this base";
    case "run_failed":
      return "the agent resolving it stopped before it finished";
    case "no_merge":
      return "the agent resolving it finished without merging the base in";
    default:
      return "";
  }
}

/**
 * One line of a task's activity for what happened to its pull request, or
 * null for a change not worth a line. `pr` names it (#41, or web#12 when a
 * task has several).
 */
export function pullRequestActivity(e: PersistedEvent, named: boolean): PullRequestActivity | null {
  const p = e.payload;
  const pr = `${named && p.repo ? str(p.repo) : ""}#${String(p.number ?? "")}`;
  const system = (text: string, quote?: string, parts?: Words): PullRequestActivity =>
    ({ who: null, actorId: null, text, quote, ...(parts ? { parts } : {}) });
  const person = (who: string, text: string, quote?: string): PullRequestActivity => ({ who: who || "Someone", actorId: null, text, quote });
  switch (e.eventType) {
    case "pull_request.opened": {
      const asked = Array.isArray(p.reviewersRequested) ? (p.reviewersRequested as string[]) : [];
      return { ...system(`opened ${pr}${p.draft ? " as a draft" : ""}${asked.length ? `, asking ${asked.join(" and ")} to review` : ""}`), byDude: true };
    }
    case "pull_request.review_rerequested": {
      const asked = Array.isArray(p.reviewersRequested) ? (p.reviewersRequested as string[]) : [];
      const refused = Array.isArray(p.reviewersRefused) ? (p.reviewersRefused as string[]) : [];
      const parts = [
        asked.length ? `asked ${asked.join(" and ")} to review ${pr} again after its fix` : "",
        refused.length ? `GitHub would not ask ${refused.join(" and ")} to review ${pr} again` : "",
        !asked.length && !refused.length && p.error ? `couldn't read who reviewed ${pr} to ask them again` : "",
      ].filter(Boolean);
      return parts.length ? { ...system(parts.join("; ")), byDude: true } : null;
    }
    case "pull_request.fix_moved":
      return { ...system(`moved ${pr} to ${str(p.to).slice(0, 7)}, a fix reviewed and tested before ${pr} showed it`), byDude: true };
    case "pull_request.commented": {
      const ignored = p.ignored === "not_permitted" ? " — not acted on: they may not wake a fixer" : "";
      // A review's body: the verdict has a line of its own (pull_request.reviewed),
      // so this one is what they wrote.
      const verb = p.kind === "changes_requested" ? "wrote, requesting changes on" : p.kind === "review" ? "reviewed" : p.kind === "line_comment" ? `commented on ${str(p.path)} in` : "commented on";
      return person(str(p.author), `${str(p.author) || "Someone"} ${verb} ${pr}${ignored}`, str(p.body));
    }
    case "pull_request.reviewed": {
      const reviews = Array.isArray(p.reviews) ? (p.reviews as Array<{ login: string; state: string }>) : [];
      if (reviews.length === 1) {
        const [r] = reviews as [{ login: string; state: string }];
        return person(r.login, `${r.login} ${reviewWords(r.state)}${r.state === "APPROVED" ? "" : " on"} ${pr}`);
      }
      if (reviews.length > 1) return system(reviews.map((r) => `${r.login} ${reviewWords(r.state)}`).join(", ") + ` on ${pr}`);
      return system(`The review on ${pr} is now ${str(p.to).replace("_", " ")}`);
    }
    case "pull_request.checks_changed": {
      const failing = Array.isArray(p.failing) ? (p.failing as string[]) : [];
      // Losing or regaining read access is its own line; a verdict that
      // changed with it is said after it.
      const access = p.diagnostic && p.diagnostic !== p.fromDiagnostic
        ? `GitHub won't show dude the checks on ${pr}`
        : p.fromDiagnostic && !p.diagnostic ? `GitHub check runs on ${pr} can be read again` : null;
      const verdict = p.to === p.from ? null
        : p.to === "failing" ? `CI ${failing.length ? `${failing.join(", ")} ` : ""}failed on ${pr}`
        : p.to === "passing" ? `Checks passed on ${pr}`
        : p.to === "pending" ? `Checks pending on ${pr}`
        : null;
      const line = [access, verdict].filter(Boolean).join("; ");
      return line ? system(line) : null;
    }
    case "pull_request.pushed":
      return person(str(p.author), `${str(p.author) || "Someone"} pushed to ${pr} on GitHub — the next fix starts from it`);
    case "pull_request.mergeable_changed":
      if (p.to === "conflicting") return system(`${pr} conflicts with its base`);
      if (p.to === "behind") return system(`${pr} is ${plural(Number(p.behindBy ?? 0), "commit")} behind its base`);
      if (p.to === "clean" && p.from !== "unknown") return system(`${pr} is up to date with its base`);
      return null;
    case "pull_request.action": {
      // A Close that asked dude to close the pull request: what GitHub did with it.
      if (p.action === "close") {
        const line = p.closed === true ? system(`closed ${pr} on GitHub with the task`)
          : system(`asked to close ${pr} with the task; GitHub did not close it`, p.error ? str(p.error) : undefined);
        return { ...line, actorId: e.actor.id };
      }
      // An agent's request: who was asked, and who was not and why.
      if (p.action === "request_review") {
        const names = (v: unknown) => (Array.isArray(v) ? v : []).map((x) => str((x as { login?: unknown })?.login ?? x)).join(" and ");
        const again = names(p.askedAgain);
        const asked = names(Array.isArray(p.logins) && Array.isArray(p.askedAgain)
          ? p.logins.filter((l) => !(p.askedAgain as unknown[]).includes(l)) : p.logins);
        const [already, refused] = [names(p.alreadyAsked), names(p.refused)];
        const [gone, unknown] = [names(p.noLongerRequested), names(p.requestUnknown)];
        const parts = [
          asked ? `asked ${asked} to review ${pr}` : "",
          again ? `asked ${again} to review ${pr} again, withdrawing the pending request first` : "",
          gone ? `withdrew the request for ${gone} to review ${pr} and could not make it again: no longer requested` : "",
          unknown ? `could not tell whether ${unknown} is still asked to review ${pr}` : "",
          already ? `did not ask ${already} again: already asked to review ${pr}` : "",
          refused ? `could not ask ${refused} to review ${pr}` : "",
        ].filter(Boolean);
        return parts.length ? { ...system(parts.join("; "), p.error ? str(p.error) : undefined), actorId: e.actor.id } : null;
      }
      // The base by name, in mono where it is shown.
      const base: Words = p.base ? [{ mono: str(p.base) }] : ["its base"];
      const target = p.number ? pr : `the branch in ${str(p.repo)}`;
      // Each line says only what the event proves: no resolved files are
      // named, since nothing records which conflicted.
      const cause = integrationCause(p.cause);
      const acts: Record<string, Words> = {
        merge: [`merged ${pr}${p.method ? ` (${str(p.method)})` : ""}`],
        "update-branch": [`updated ${pr}'s branch`],
        "rerun-failed": [`re-ran ${plural(Number(p.rerun ?? 0), "failed check")} on ${pr}`],
        reviewers: [`asked ${Array.isArray(p.logins) ? (p.logins as string[]).join(" and ") : "someone"} to review ${pr}`],
        "resolve-conflicts": [p.status === "queued" ? `queued conflict resolution for ${pr}; the next capable writer will integrate the base` : `asked dude to resolve the conflicts on ${pr}`],
        "base-sync-writing": [`writer ${str(p.runId)} is integrating `, ...base, ` in ${str(p.repo)}; the merge is reviewed like any other fix`],
        "merge-base": ["merged ", ...base, ` into ${target} on GitHub; tested again if it touched the task's files`],
        "integration-started": ["started resolving ", `${target}'s conflicts with `, ...base],
        "integration-completed": ["resolved ", `${target}'s conflicts with `, ...base, ", then reviewed and tested it"],
        "integration-refused": p.cause === "run_failed"
          ? ["base merge Run failed", p.error ? `: ${str(p.error)}` : "", " while merging ", ...base, ` into ${target}`]
          : ["could not resolve ", `${target}'s conflicts with `, ...base, cause ? `: ${cause}` : ""],
        "not-opened": [`opened no pull request for the fix's change in ${str(p.repo)}: #${String(p.number ?? "")} there was closed, and a person chose to go on without it`],
      };
      const parts = acts[str(p.action)];
      if (!parts) return null;
      const marked = parts.some((x) => typeof x !== "string") ? parts : undefined;
      const line = system(plainWords(parts), undefined, marked);
      // dude's own: the workflow merged or resolved; a person's otherwise.
      return e.actor.type === "system" ? { ...line, byDude: true } : { ...line, actorId: e.actor.id };
    }
    case "pull_request.merged":
      return system(`${pr} was merged`);
    case "pull_request.closed":
      return system(`${pr} was closed without merging`);
    case "pull_request.updated":
      return p.from === "closed" && p.to === "open" ? system(`${pr} was reopened`) : null;
    default:
      return null;
  }
}
