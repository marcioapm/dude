import { useState, type HTMLAttributes, type ReactNode } from "react";
import { prActualChecks, prCheckDiagnostic, prCheckDiagnosticFix, prCheckDiagnosticReason, prCheckRank, prCheckSkipped, prChecksSummary, prReviewSummary, reviewWords, type PrCheck } from "@dude/domain";
import { cx } from "../util/cx.ts";
import { formatDuration } from "../util/format.ts";
import { Icon, type IconName } from "../icons/index.tsx";
import { GitHubFace } from "./GitHubUserLine.tsx";
import { PrChip, type PrChipPullRequest } from "./PrChip.tsx";
import styles from "./PullRequestPanel.module.css";

export interface PullRequestPanelProps extends Omit<HTMLAttributes<HTMLElement>, "title"> {
  readonly pr: PrChipPullRequest & { readonly title: string; readonly headBranch?: string | undefined };
  /** Lines added and removed, when known. */
  readonly additions?: number | undefined;
  readonly deletions?: number | undefined;
  /** At the foot: what can be done (Open on GitHub; merge, once dude can). */
  readonly actions?: ReactNode;
  /** Under the actions, muted: why it waits, in words. */
  readonly note?: ReactNode;
  /**
   * An action at the end of a fact's line, as GitHub's page puts one: "Re-run
   * failed" by the checks, "Update branch" by how it stands against its
   * base, "show" by the threads, "Request review" after the reviewers.
   */
  readonly factActions?: Partial<Record<FactKind, ReactNode>> | undefined;
  /** Under a kind's last line, at its text's indent: asking for a review opens under the reviewers. */
  readonly factUnder?: Partial<Record<FactKind, ReactNode>> | undefined;
  /** After what to do about checks dude cannot read: a link to where it is done. */
  readonly diagnosticAction?: ReactNode;
  /**
   * A conflict with its base, beyond the fact: dude resolving it now (no
   * action is offered), or the person it waits on to ask (their name).
   */
  readonly conflict?: { readonly resolving?: boolean | undefined; readonly waitingFor?: string | undefined } | undefined;
}

/** A reviewer's line, by their latest word: its tone and glyph (the words are `reviewWords`). */
const REVIEW_MARK: Record<string, { tone: Tone; glyph: IconName }> = {
  APPROVED: { tone: "ok", glyph: "check" },
  CHANGES_REQUESTED: { tone: "bad", glyph: "file-diff" },
  COMMENTED: { tone: "neutral", glyph: "comments" },
};

/** The facts a panel lists, by what they are about. */
export type FactKind = "checks" | "reviews" | "base" | "threads";

type Tone = "ok" | "bad" | "attention" | "neutral";

interface Fact {
  readonly kind?: FactKind;
  readonly tone: Tone;
  readonly glyph: IconName;
  readonly text: ReactNode;
  readonly trailing?: ReactNode;
  readonly children?: ReactNode;
}

/**
 * A pull request as a panel: its number and title linking to GitHub, its
 * one state, where it goes, and what is true of it — checks (by name when
 * the forge reports them), reviews (by person when it does), how it stands
 * against its base, open threads. What is not known is not said.
 */
export function PullRequestPanel({ pr, additions, deletions, actions, note, factActions, factUnder, diagnosticAction, conflict, className, ...rest }: PullRequestPanelProps) {
  const facts: Fact[] = [];
  if (pr.state === "merged") facts.push({ tone: "ok", glyph: "merge", text: "Merged" });

  // Checks: by name when the forge sent them, else the one word.
  if (typeof pr.checks !== "string") {
    // A diagnostic entry is no check: it is the warning below, not a row.
    // A skipped one ran nothing: counted apart after the line, never a row.
    const actual = prActualChecks(pr.checks);
    const skipped = actual.filter(prCheckSkipped);
    const checks = actual.filter((c) => !prCheckSkipped(c));
    const diagnostic = prCheckDiagnostic(pr.checks);
    const ranked = (rank: number) => checks.filter((c) => prCheckRank(c) === rank).length;
    const [failing, stopped, running, passed] = [ranked(0), ranked(1), ranked(2), ranked(3)];
    // None yet on this head (a fix just pushed): CI has not reported, which
    // is not passing. All skipped: CI reported, and nothing ran.
    const none = checks.length === 0;
    const summary = none
      ? diagnostic ? "No checks could be read" : skipped.length > 0 ? "No checks ran on this commit" : "No checks reported on this commit yet"
      : failing > 0
        ? `${failing} of ${checksWord(checks.length)} failing`
        : running > 0
          ? `Checks running · ${checks.length - running} of ${checks.length} done`
          : stopped > 0
            ? `${passed} of ${checksWord(checks.length)} passed`
            : diagnostic ? `${checksWord(checks.length, "readable ")} passing` : `All ${checksWord(checks.length)} passing`;
    // Green only when every check that ran passed and every check could be read.
    const green = !none && passed === checks.length && !diagnostic;
    facts.push({
      kind: "checks",
      tone: none && !diagnostic ? "neutral" : failing > 0 ? "bad" : green ? "ok" : "attention",
      // Once nothing runs, one stopped short is the rows' stop, not the running ring.
      glyph: none ? "circle" : failing > 0 ? "circle-x" : green ? "circle-check" : stopped > 0 && running === 0 ? "stop" : "circle-dotted",
      text: (
        <>
          <b>{summary}</b>
          {skipped.length > 0 ? (
            <span className={styles["muted"]} title={`Skipped: ${skipped.map((c) => c.name).join(", ")}`} data-testid="pr-checks-skipped">
              {" "}· {skipped.length} skipped
            </span>
          ) : null}
        </>
      ),
      children: checks.length > 0 ? <CheckRows checks={checks} /> : undefined,
    });
    if (diagnostic) {
      const fix = prCheckDiagnosticFix(diagnostic);
      facts.push({
        tone: "attention",
        glyph: "warning",
        text: <span role="note">{prCheckDiagnosticReason(diagnostic)}</span>,
        children: fix ? <p className={styles["diagnostic"]}>{fix}{diagnosticAction ? <> {diagnosticAction}</> : null}</p> : undefined,
      });
    }
  } else {
    const words = { failing: ["bad", "circle-x", "Checks failing"], pending: ["attention", "circle-dotted", "Checks pending"], passing: ["ok", "circle-check", "Checks passing"], unknown: ["neutral", "circle", "No checks reported yet"] } as const;
    const [tone, glyph, text] = words[prChecksSummary(pr.checks)];
    if (pr.state !== "merged" || tone !== "neutral") facts.push({ kind: "checks", tone, glyph, text });
  }

  // Reviews: by person when the forge sent them — each one's latest word,
  // as the sync keeps them (forge.latestReviews) — else the verdict. One
  // asked again owes another look, their earlier word muted after it.
  if (pr.reviews?.length) {
    for (const r of pr.reviews) {
      const mark = REVIEW_MARK[r.state.toUpperCase()] ?? { tone: "neutral", glyph: "eye" };
      const words = reviewWords(r.state);
      const again = r.rerequested === true;
      const user = { login: r.login, avatarUrl: r.avatarUrl, team: r.team };
      facts.push({
        kind: "reviews",
        tone: again ? "attention" : mark.tone,
        glyph: again ? "circle-dotted" : mark.glyph,
        text: (
          <span className={styles["who"]}>
            <GitHubFace user={user} size={20} />
            <b>{r.login}</b> {again ? <>· asked again <span className={styles["muted"]}>· {words} before</span></> : r.state.toUpperCase() === "REQUESTED" ? `· ${words}` : words}
          </span>
        ),
      });
    }
  } else if (pr.state === "open" || pr.state === "draft") {
    const review = prReviewSummary(pr);
    facts.push(
      review === "approved"
        ? { kind: "reviews", tone: "ok", glyph: "check", text: "Approved" }
        : review === "changes_requested"
          ? { kind: "reviews", tone: "bad", glyph: "file-diff", text: "Changes requested" }
          : { kind: "reviews", tone: "neutral", glyph: "eye", text: "No review yet" },
    );
  }

  if (pr.state === "open" || pr.state === "draft") {
    const base = pr.baseBranch ? <span className="ds-mono">{pr.baseBranch}</span> : "its base";
    if (pr.unresolvedThreads) facts.push({ kind: "threads", tone: "attention", glyph: "comments", text: `${pr.unresolvedThreads} unresolved comment${pr.unresolvedThreads === 1 ? "" : "s"}` });
    if (pr.mergeable === "conflicting" && conflict?.resolving) {
      // dude is at work on it: no action, nothing for anyone to do yet.
      facts.push({ kind: "base", tone: "attention", glyph: "circle-dotted", text: <>Conflicts with {base} · <b>dude is resolving it</b></> });
    } else if (pr.mergeable === "conflicting") {
      facts.push({
        kind: "base", tone: "bad", glyph: "git-conflict", text: <>Conflicts with {base}</>,
        trailing: conflict?.waitingFor ? <span className={styles["muted"]} data-testid="pr-conflict-waiting">Waiting for {conflict.waitingFor}</span> : undefined,
      });
    } else if (pr.behindBy) facts.push({ kind: "base", tone: "neutral", glyph: "arrow-up", text: <>{pr.behindBy} commit{pr.behindBy === 1 ? "" : "s"} behind {base} · no conflicts</> });
    else if (pr.mergeable === "clean") facts.push({ kind: "base", tone: "ok", glyph: "arrow-up", text: <>Up to date with {base}</> });
  }

  return (
    <section className={cx(styles["root"], className)} aria-label={`Pull request #${pr.number}`} {...rest}>
      <header className={styles["head"]}>
        <Icon name="github" size={16} className={styles["gh"]} />
        <a className={styles["title"]} href={pr.url} target="_blank" rel="noreferrer">
          #{pr.number} {pr.title}
        </a>
        <PrChip pr={pr} showNumber={false} />
      </header>
      <div className={cx(styles["where"], "ds-mono")}>
        {[pr.repositoryName, pr.headBranch && pr.baseBranch ? `${pr.headBranch} → ${pr.baseBranch}` : pr.headBranch].filter(Boolean).join(" · ")}
        {additions !== undefined && deletions !== undefined ? (
          <>
            {" · "}
            <span className={styles["add"]}>+{additions}</span> <span className={styles["del"]}>−{deletions}</span>
          </>
        ) : null}
      </div>
      <ul className={styles["facts"]}>
        {facts.map((f, i) => {
          // A kind's action sits on its last line, and what opens under it after: after every reviewer, not each.
          const last = f.kind !== undefined && facts.findLastIndex((g) => g.kind === f.kind) === i ? f.kind : undefined;
          // A conflict dude is resolving, or that waits on someone else, offers nothing to press.
          const quiet = last === "base" && pr.mergeable === "conflicting" && (conflict?.resolving || conflict?.waitingFor);
          return (
            <li key={i} data-fact={f.kind}>
              <span className={styles["fact"]}>
                <Icon name={f.glyph} size={14} className={cx(styles["glyph"], styles[f.tone])} data-tone={f.tone} />
                <span className={styles["factText"]}>{f.text}</span>
                {f.trailing}
                {last && !quiet ? factActions?.[last] : null}
              </span>
              {f.children}
              {last && factUnder?.[last] ? <div className={styles["under"]}>{factUnder[last]}</div> : null}
            </li>
          );
        })}
      </ul>
      {actions ? <div className={styles["actions"]}>{actions}</div> : null}
      {note ? <p className={styles["note"]}>{note}</p> : null}
    </section>
  );
}

/** "1 check", "26 readable checks". */
function checksWord(n: number, kind = ""): string {
  return `${n} ${kind}${n === 1 ? "check" : "checks"}`;
}

/** How many check rows show before "Show N more". */
export const CHECK_ROWS_SHOWN = 8;

/** A row's mark, by its rank: failed, stopped short, running, passed. */
const CHECK_MARK = [
  { glyph: "cross", tone: "bad" },
  { glyph: "stop", tone: "attention" },
  { glyph: "circle-dotted", tone: "attention" },
  { glyph: "check", tone: "ok" },
] as const satisfies ReadonlyArray<{ glyph: IconName; tone: Tone }>;

/**
 * The checks that ran, what needs looking at first: failed, stopped short,
 * running, passed (the forge's order within each). Eight show; the rest
 * open in place behind "Show N more", and fold back with "Show fewer".
 */
function CheckRows({ checks }: { readonly checks: ReadonlyArray<PrCheck> }) {
  const [open, setOpen] = useState(false);
  const ordered = checks.map((c, i) => ({ c, i, rank: prCheckRank(c) })).sort((a, b) => a.rank - b.rank || a.i - b.i);
  // Under the cap there is nothing to open, and a list that shrank under it
  // and grew back comes back folded.
  const expanded = open && ordered.length > CHECK_ROWS_SHOWN;
  if (open && !expanded) setOpen(false);
  const shown = expanded ? ordered : ordered.slice(0, CHECK_ROWS_SHOWN);
  const hidden = ordered.slice(shown.length);
  return (
    <ul className={styles["checks"]}>
      {shown.map(({ c, i, rank }) => {
        const mark = CHECK_MARK[rank];
        const word = checkRowWord(c, rank);
        return (
          <li key={i} data-rank={rank}>
            <Icon name={mark.glyph} size={12} className={cx(styles["glyph"], styles[mark.tone])} data-tone={mark.tone} />
            <span className={styles["checkName"]}>{c.name}</span>
            {word ? <span className={styles["muted"]}>{word}</span> : c.durationMs ? <span className={styles["muted"]}>{formatDuration(c.durationMs)}</span> : null}
            {c.url ? (
              <a href={c.url} target="_blank" rel="noreferrer">
                log
              </a>
            ) : null}
          </li>
        );
      })}
      {ordered.length > CHECK_ROWS_SHOWN ? (
        <li className={styles["moreRow"]}>
          <button type="button" className={styles["more"]} aria-expanded={expanded} onClick={() => setOpen(!expanded)} data-testid="pr-checks-more">
            {expanded ? "Show fewer" : `Show ${hidden.length} more${hidden.every((h) => h.rank === 3) ? " passing" : ""}`}
            <Icon name={expanded ? "chevron-up" : "chevron-down"} size={12} />
          </button>
        </li>
      ) : null}
    </ul>
  );
}

/** Stopped short says how; not yet running says what it waits in (queued, waiting for an approval). */
function checkRowWord(c: PrCheck, rank: number): string | null {
  const status = c.status.toLowerCase();
  if (rank === 1) return (c.conclusion ?? "").toLowerCase().replaceAll("_", " ");
  if (rank === 2) return status === "in_progress" ? "running" : status.replaceAll("_", " ");
  return null;
}
