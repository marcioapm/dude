/**
 * One task: what was asked, who is on it, where it stands, and what each
 * agent did about it.
 *
 * The header says what it is and who it is for: where it sits, its title,
 * its pull requests' states, and its people (the owner with the agent
 * working for them on their face). Below it, tabs in the order a person
 * asks: Overview (what it is doing, what needs a person, what it cost, its
 * pull requests and its branch: what a task opens on), Changes (the
 * branch's changes), Chat, Findings (every review finding), Sessions (every
 * agent that ran down the left, the one open beside them: its conversation
 * and its changes), Files (what they left), and Activity (who did what, by
 * name).
 *
 * A task started over has several attempts, and the page shows one: the
 * current one unless another is picked in the header, beside its branch.
 * The header's status, branch and pull requests, the pipeline, time and
 * cost, the findings, sessions and files are that attempt's; an earlier
 * one is only to read. Goal, owner, Activity (every attempt) and Servers
 * are the task's whatever attempt is shown.
 *
 * Driven by the task's event stream, so a phase starting, a finding
 * landing or the PR opening appears without a reload; a dropped stream
 * is said by the shell, and the page re-reads when it is back.
 */

import { flushSync } from "react-dom";
import { createContext, useCallback, useContext, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import {
  PageWithRail,
  PageRail,
  PageRailBlock,
  FacetList,
  FINDING_STATUSES,
  FINDING_STATUS_SPECS,
  FINDING_SEVERITIES,
  FINDING_SEVERITY_SPECS,
  AgentAvatar,
  Duration,
  FindingGroup,
  FindingRow,
  Markdown,
  ReviewQuestionList,
  PersonAvatar,
  PersonLine,
  PlanMeter,
  PrChip,
  PullRequestPanel,
  prSpecOf,
  prStateOf,
  SessionItemContent,
  SearchSelector,
  type SearchSelectorProps,
  StartChoice,
  StatusMark,
  StepList,
  StepRow,
  Timeline,
  TimelineItem,
  planProgress,
} from "@dude/design-system/components";
import { KeyValueList, Badge, Button, Callout, EmptyState, LinkButton, Select, Spinner, Tab, TabList, TabPanel, Tabs } from "@dude/design-system/primitives";
import { formatUsd, plural, type IconName } from "@dude/design-system";
import { DEFAULT_RUN_ROLE, EventTypes, atFixBar, NOT_STARTED_STATUSES, POLICY_WHY, RESOLUTION_LABEL, TERMINAL_RUN_STATUSES, blockerList, decidesQuietly, isConductor, keyList, reviewerCategoryInSentence, runDoer, runLabel, type MachineResetPayload, type PersistedEvent, type TaskResolution, type TaskStatus } from "@dude/domain";
import type { ApiClient, Artifact, Finding, MergeMethod, PullRequest, ReviewQuestion, Run, TaskDetail, TaskSource, Verification } from "../api/client.ts";
import { ApiError } from "../api/client.ts";
import { actorName, humanActor, planFrom, turnRetriedNotice } from "../api/conversation.ts";
import { shortError } from "../escalation.ts";
import { instant } from "../instant.ts";
import { AGENT_CHATTER, cameBack, useReloadOnEvents } from "../hooks/useEventStream.ts";
import { useServers } from "../hooks/useServers.ts";
import { useTaskImages } from "../hooks/useTaskImages.tsx";
import { firstName } from "@dude/design-system";
import { usePeople, type People } from "../people.tsx";
import { FilesSection } from "./FilesSection.tsx";
import { CredentialWaitPanel, OwnerGithubWarning, credentialLabel } from "../ownerGitHub.tsx";
import { VerificationSection } from "./VerificationSection.tsx";
import { inFacet, withCounts } from "./facets.ts";
import { EscalationPanel } from "./EscalationPanel.tsx";
import { StalledPanel, stalledForOwner } from "./StalledPanel.tsx";
import { NotFound } from "./NotFound.tsx";
import { DudeMark, dudeName } from "../DudeMark.tsx";
import { RunScreen, type StoppedRun } from "./RunScreen.tsx";
import { RunReplacement, runStatusLabel, runStatusShown } from "../runPresentation.tsx";
import { ChatSection, stoppedForPickUp } from "./ChatSection.tsx";
import { EndedLedgers } from "./endedLedgers.ts";
import { OwnerSelect } from "./OwnerSelect.tsx";
import { TaskMachineRaises } from "./actions.tsx";
import { moveWords, roleLabel, taskRaisedMachines } from "../machines.ts";
import { ServersAside } from "./ServersAside.tsx";
import { ServersSection, serversTab } from "./ServersSection.tsx";
import { existingTask, TaskDialog } from "./TaskDialog.tsx";
import { PullRequestActions } from "./PullRequestActions.tsx";
import { PickUpDialog, StoppedNotice, stopOf, useRecoveryOptions } from "./Recovery.tsx";
import type { RecoverAction } from "../api/client.ts";
import { GitHubBody } from "../GitHubBody.tsx";
import { pullRequestActivity, resolvingConflicts } from "../pullRequests.ts";
import { MonoWords } from "../monoWords.tsx";
import { BlockedNotice, TaskRelationsSection, TaskStartGate, openBlockers, refusedWords, useRelations } from "./Relations.tsx";
import { TaskMenu, notYours, useTaskLifecycle, waitingOn } from "./TaskLifecycle.tsx";
import { StopButton, StopDialog, inProgress, liveItemsOf, openPullRequestsOf, stopMenuItem } from "./TaskStop.tsx";
import { refusedBlockers } from "../api/client.ts";
import type { NavProject } from "@dude/design-system";
import { attemptScoped, formatPlace, type TaskTab } from "../place.ts";
import { attemptOfRun, attemptOfWork, attemptStarts, attemptMark, attemptsOf, closedAtStartOver, eventAttempts, isAdoptedPr, prInAttempt, prOfEvent, runsById, setAsideOf, type RunsById, type SetAside } from "../attempts.ts";
import { SourceLine } from "./StartsFrom.tsx";
import { HeldPanel } from "./HeldPanel.tsx";
import { heldAtGate, sentBackFromGate } from "../beforePullRequest.ts";
import { BeforePullRequestControl } from "./BeforePullRequestControl.tsx";
import { AutoPreviewControl } from "./AutoPreviewControl.tsx";
import { DriverEnded, DriverSwitch, driverMode } from "@dude/design-system/components";
import { DriverConfirmation, useDriverSwitch } from "./DriverSwitch.tsx";
import { EarlierFeedbackTab, FeedbackTab, FeedbackTray, MergeHoldChip, useTaskFeedbackPage } from "./FeedbackSection.tsx";
import { FeedbackProvider, ROUTED_WORDS } from "../feedback.tsx";
import { CommentingNote, CommentingNotices, CommentingUnavailable, PreviewWayIn, commentingNoticeShown, usePictures, usePreviewCommenting } from "./PreviewCommenting.tsx";
import { OriginLine, TaskOrigin } from "../chatOrigin.tsx";
import { ChangesTab, RUN_DIFF_EVERY_MS, type RunDiffsMoved } from "./ChangesTab.tsx";
import { LostAsker, NeedsYou, TaskOverview, lostQuestion, openAgentQuestions, openPersonQuestions } from "./TaskOverview.tsx";

export interface TaskScreenProps {
  client: ApiClient;
  taskId: string;
  /** A session to show open on the Sessions tab: the page opens there, on its attempt. */
  runId?: string | undefined;
  onOpenRun: (runId: string) => void;
  /**
   * The page moved to another tab or attempt: the URL should say the tab,
   * and the attempt when it is not the current one. `replace` when only the
   * tab changed, so Back goes to where the page was before, not each tab.
   */
  onNavigate?: ((tab: TaskTab | undefined, attempt: number | undefined, replace: boolean) => void) | undefined;
  /** The tab the URL names, to open on. */
  tab?: TaskTab | undefined;
  /** The attempt the URL names; none is the current one. */
  attempt?: number | undefined;
  /** Where it sits, shown at the top: Project › Epic › KEY. */
  breadcrumb?: ReactNode;
  /** Leave for somewhere that exists, when this task does not. */
  onBack: () => void;
  /** The navigation tree: what the relation picker searches. */
  tree?: ReadonlyArray<NavProject> | undefined;
  /** Open a related task by its key. */
  onOpenTask?: ((key: string) => void) | undefined;
}

/** A run's plan, as its latest `agent.plan.updated` left it: for the running step's line. */
type Plans = ReadonlyMap<string, { done: number; total: number; current: string | null }>;

/**
 * The servers.changed that start, end, park or wake a preview run, or
 * carry its lux state (running, or failed on its own): the Sessions tab
 * lists it, so the task is read again. Not a server's own state change,
 * which only the servers re-read for.
 */
const RUN_CHANGES: ReadonlySet<string> = new Set(["created", "submitted", "stopped", "failed", "parked", "resumed"]);
function changesRun(payload: unknown): boolean {
  const p = (payload ?? {}) as { change?: unknown; luxState?: unknown };
  return RUN_CHANGES.has(String(p.change)) || typeof p.luxState === "string";
}

/** Both ways to start a task look alike: no project or button prefers one. */
const START_VARIANT = "secondary" as const;
/** What changes the task's feedback, or where a batch submitted now would go. */
const FEEDBACK_EVENTS: ReadonlySet<string> = new Set([
  EventTypes.FeedbackSubmitted, EventTypes.FeedbackDelivered, EventTypes.FeedbackReplied, EventTypes.FeedbackResolved,
  EventTypes.FeedbackReopened, EventTypes.FeedbackOutdated, EventTypes.RunCreated, EventTypes.RunCompleted, EventTypes.RunFailed, EventTypes.RunChecksJudged, EventTypes.RunChecksDecided,
]);

/** Under the pull request the task took over: dude works on it and opened none of its own. */
export const ADOPTED_PR_NOTE = "Existing pull request: dude pushes to it and opened none";

const urlTab = (tab: string): TaskTab | undefined => (tab === "overview" ? undefined : (tab as TaskTab));
const ago = (at: string) => <Duration ms={Math.max(0, Date.now() - Date.parse(at))} format="age" tone="muted" />;
const phasesOf = (runs: readonly Run[], attempt: number) =>
  runs.filter((r) => r.phase && r.attempt === attempt).sort((a, b) => a.createdAt.localeCompare(b.createdAt));
const fileCount = (list: readonly Artifact[]) => new Set(list.map((a) => a.name)).size;

export function filterFindings(findings: readonly Finding[], statuses: readonly string[], severities: readonly string[]) {
  return findings.filter((f) => inFacet(statuses, f.status) && inFacet(severities, f.severity));
}

export function TaskScreen({ client, taskId, runId, onOpenRun, onNavigate, tab: openTab, attempt: urlAttempt, breadcrumb, onBack, tree, onOpenTask }: TaskScreenProps) {
  // A session's URL is the Sessions tab with it open, on its attempt; the
  // task's URL names the tab and the attempt when it is not the current
  // one. A tab or attempt picked here is written back. A URL naming no tab
  // opens on Overview, for a conductor's task too (null: that default).
  const [chosenTab, setTab] = useState<string | null>(openTab ?? null);
  // The attempt picked, null for the current one. Kept on Activity and
  // Servers, whose URLs never name one: back on a tab that shows one
  // attempt, it is still the one shown.
  const [chosenAttempt, setChosenAttempt] = useState<number | null>(attemptScoped(openTab) ? (urlAttempt ?? null) : null);
  // A session left here before the URL says so (or with no URL to say it).
  const [leftRun, setLeftRun] = useState<string | undefined>(undefined);
  const [lastPlace, setLastPlace] = useState({ runId, openTab, urlAttempt });
  // Where this page last sent the URL: arriving there keeps the tab picked,
  // Overview too, which the URL does not name.
  const [sent, setSent] = useState<{ tab: TaskTab | undefined; attempt: number | undefined } | null>(null);
  if (lastPlace.runId !== runId || lastPlace.openTab !== openTab || lastPlace.urlAttempt !== urlAttempt) {
    setLastPlace({ runId, openTab, urlAttempt });
    setLeftRun(undefined);
    setSent(null);
    if (!runId) {
      if (sent === null || sent.tab !== openTab || sent.attempt !== urlAttempt) setTab(openTab ?? null);
      if (attemptScoped(openTab)) setChosenAttempt(urlAttempt ?? null);
    }
  }
  const openedRun = runId && runId !== leftRun ? runId : undefined;
  const asked = openedRun ? "sessions" : chosenTab;
  // The open session is memoised: these keep their identity and read the latest render's closures.
  const latest = useRef({ pickTab: (_tab: string) => {}, toCurrent: () => {}, selector: (_title: ReactNode): ReactNode => null });
  const openServers = useCallback(() => latest.current.pickTab("servers"), []);
  const toCurrent = useCallback(() => latest.current.toCurrent(), []);
  // The session shown when none is asked for: the last one open, else one
  // picked the first time Sessions shows (what is running, else the newest)
  // and kept — a phase ending must not swap it under someone reading.
  const [picked, setPicked] = useState<string | null>(null);
  const [item, setItem] = useState<TaskDetail | null>(null);
  const [missing, setMissing] = useState(false);
  const [findings, setFindings] = useState<Finding[]>([]);
  const [questions, setQuestions] = useState<ReviewQuestion[]>([]);
  const [verifications, setVerifications] = useState<Verification[]>([]);
  const [findingStatuses, setFindingStatuses] = useState<string[]>([]);
  const [findingSeverities, setFindingSeverities] = useState<string[]>([]);
  const [artifacts, setArtifacts] = useState<Artifact[]>([]);
  const [pullRequests, setPullRequests] = useState<PullRequest[]>([]);
  const [events, setEvents] = useState<PersistedEvent[]>([]);
  const ledger = useRef<PersistedEvent[]>([]);
  const [problem, setProblem] = useState<string | null>(null);
  // The task's ended conductors' ledgers, read once while its page is open.
  const endedLedgers = useMemo(() => new EndedLedgers(client), [client, taskId]); // eslint-disable-line react-hooks/exhaustive-deps -- one per task
  const [delivering, setDelivering] = useState(false);
  // Overview's open disclosures, kept while the page is: back on Overview they are as they were left.
  const [overviewOpen, setOverviewOpen] = useState<ReadonlySet<string>>(() => new Set());
  const [editing, setEditing] = useState(false);
  const people = usePeople();
  // What the open session shows of its task: the owner, the same object while
  // it is the same person, so the session is not redrawn for every reload here.
  const ownerId = item?.owner?.id ?? null;
  const sessionTask = useMemo(() => ({ owner: item?.owner ?? null }), [ownerId]); // eslint-disable-line react-hooks/exhaustive-deps -- `ownerId` stands for the owner
  // Bumped on each reload, for the sections that read their own data.
  const [version, setVersion] = useState(0);
  const [feedbackVersion, setFeedbackVersion] = useState(0);
  // The organization's merge method, read once for every pull request here.
  const [mergeMethod, setMergeMethod] = useState<MergeMethod>("squash");
  useEffect(() => {
    void client.githubSettings().then((s) => setMergeMethod(s.mergeMethod), () => undefined);
  }, [client]);

  // Loads overlap when events come quickly: a slower, older one must not
  // put back what a newer one replaced.
  const loads = useRef(0);
  const applied = useRef(0);
  // Set by a feedback event: the next stream re-read (throttled, so one per burst) re-reads feedback too.
  const feedbackDirty = useRef(false);
  // `byStream`: a re-read for the event stream, which re-reads feedback only after the events that change it;
  // any other is the page's own action (start, mark done, a PR merged…), after which feedback is read too.
  const load = useCallback(async (byStream = false) => {
    const seq = ++loads.current;
    setVersion((v) => v + 1);
    if (!byStream || feedbackDirty.current) setFeedbackVersion((v) => v + 1);
    feedbackDirty.current = false;
    // The ledger is for who did what and the plans; the page stands without
    // it. Only what is new since the last read is fetched, beside the rest.
    const since = ledger.current.at(-1)?.cursor ?? 0;
    const more = allEvents(client, taskId, since).catch(() => [] as PersistedEvent[]);
    try {
      const [fresh, f, q, p, a, v] = await Promise.all([
        client.getTask(taskId),
        client.listFindings(taskId),
        // A backend without reviewer questions leaves none shown.
        client.reviewQuestions(taskId).catch(() => ({ questions: [] as ReviewQuestion[] })),
        client.listPullRequests(taskId),
        client.listArtifacts(taskId),
        // Only the tester's: a backend without it leaves the page as it was.
        client.listVerification(taskId).catch(() => ({ verifications: [] as Verification[] })),
      ]);
      if (seq > applied.current) {
        applied.current = seq;
        setItem(fresh);
        setFindings(f.findings);
        setQuestions(q.questions);
        setVerifications(v.verifications);
        setArtifacts(a.artifacts);
        setPullRequests(p.pullRequests);
      }
    } catch (err) {
      if (err instanceof ApiError && err.status === 404) setMissing(true);
      else setProblem(err instanceof Error ? err.message : String(err));
    }
    // What the ledger holds once this read is in, not before: an overlapping load may have added the same events meanwhile.
    const fetched = await more;
    const last = ledger.current.at(-1)?.cursor ?? 0;
    const unseen = fetched.filter((e) => e.cursor > last);
    if (unseen.length > 0) {
      ledger.current = [...ledger.current, ...unseen];
      setEvents(ledger.current);
    }
  }, [client, taskId]);

  useEffect(() => {
    void load(true);
  }, [load]);
  const reload = useCallback(() => void load(), [load]);
  const driverControl = useDriverSwitch(client, taskId, reload);

  // What an agent says and does as it works changes nothing on this page
  // but the open session, which has its own stream: no re-read for those.
  // (Its plan and what it spends still re-read: the pipeline and cost show them.)
  // The servers change on their own stream event: they are re-read, and
  // the rest of the page only for a servers.changed that starts or ends a
  // preview run (RUN_CHANGES), not for each server's state change. A
  // stream that comes back replays nothing, so its return re-reads the
  // servers too: they may have moved while nothing could say so.
  const [serversVersion, setServersVersion] = useState(0);
  const [relationsVersion, setRelationsVersion] = useState(0);
  // Sessions whose checkout moved since Pending work last re-read them; never the page's `version`.
  const [runDiffs, setRunDiffs] = useState<RunDiffsMoved>({ n: 0, runs: [] });
  const diffRuns = useRef(new Set<string>());
  const diffTimer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  useEffect(() => () => clearTimeout(diffTimer.current), []);
  // Feedback is re-read on its own events and on a Run starting or ending (which moves where a batch goes), not on every reload.
  const stream = useReloadOnEvents({ client, taskId }, () => void load(true), undefined, (e) => {
    // A session's checkout moved: only Pending work reads it, for that session alone, coalesced.
    if (e.eventType === EventTypes.RunDiffUpdated) {
      if (e.runId) diffRuns.current.add(e.runId);
      if (diffTimer.current === undefined) {
        diffTimer.current = setTimeout(() => {
          diffTimer.current = undefined;
          const runs = [...diffRuns.current];
          diffRuns.current.clear();
          setRunDiffs((was) => ({ n: was.n + 1, runs }));
        }, RUN_DIFF_EVERY_MS);
      }
      return true;
    }
    if (FEEDBACK_EVENTS.has(e.eventType)) feedbackDirty.current = true;
    if (e.eventType === EventTypes.ServersChanged) {
      setServersVersion((v) => v + 1);
      return !changesRun(e.payload);
    }
    // Relations are read on their own: a change to them re-reads only them.
    if (e.eventType === EventTypes.RelationsChanged) {
      setRelationsVersion((v) => v + 1);
      return true;
    }
    return AGENT_CHATTER.has(e.eventType);
  });
  const wasStream = useRef(stream);
  useEffect(() => {
    if (cameBack(wasStream.current, stream)) {
      setServersVersion((v) => v + 1);
      setFeedbackVersion((v) => v + 1);
    }
    wasStream.current = stream;
  }, [stream]);
  const servers = useServers(client, { taskId }, serversVersion);
  // The images its goal and criteria show, in place.
  const taskImages = useTaskImages(client);
  // A stopped task's ways back, read again whenever the page is.
  const recovery = useRecoveryOptions(client, item);
  const [pickingUp, setPickingUp] = useState<RecoverAction | null>(null);
  const [stopping, setStopping] = useState(false);
  // What it waits on and what waits on it: with the page's reads, and on relations.changed.
  const { relations, reload: reloadRelations } = useRelations(client, taskId, version + relationsVersion);
  // Close, Reopen, Archive, Unarchive: the header's menu, the notices, the dialogs.
  const waiting = useMemo(() => waitingOn(relations?.blocks ?? []), [relations]);
  // What Stop, Close, Archive and the pick-up name: the task's open pull requests and its live Runs.
  const openPrs = item ? openPullRequestsOf(item, pullRequests) : [];
  const live = item ? liveItemsOf(item) : [];
  const lifecycle = useTaskLifecycle({ client, task: item, people, tree: tree ?? [], waiting, pullRequests: openPrs, live, onChanged: reload });

  const deliver = async () => {
    setDelivering(true);
    setProblem(null);
    try {
      await client.deliver(taskId);
      await load();
    } catch (err) {
      setProblem(refusedWords(err, item?.key ?? "This task") ?? (err instanceof ApiError ? err.message : "Could not start delivery."));
      if (refusedBlockers(err)) reloadRelations();
    } finally {
      setDelivering(false);
    }
  };

  // Talk it through: the conductor starts, in Chat, and plans with the
  // person; nothing is built until it decides to.
  const talk = async () => {
    setDelivering(true);
    setProblem(null);
    try {
      await client.talk(taskId);
      latest.current.pickTab("chat");
      await load();
    } catch (err) {
      setProblem(refusedWords(err, item?.key ?? "This task") ?? (err instanceof ApiError ? err.message : "Could not start the conductor."));
      if (refusedBlockers(err)) reloadRelations();
    } finally {
      setDelivering(false);
    }
  };

  // Every attempt, newest first; the current is the highest. The one shown:
  // the open session's (a conductor's too), else the one picked, else the current.
  const attempts = useMemo(() => attemptsOf(item?.runs ?? []), [item]);
  const byId = useMemo(() => runsById(item?.runs ?? []), [item]);
  const current = attempts[0] ?? 1;
  const many = attempts.length > 1;
  const openedRow = openedRun ? byId.get(openedRun) : undefined;
  const shown = openedRow ? attemptOfRun(openedRow, current)
    : chosenAttempt !== null && attempts.includes(chosenAttempt) ? chosenAttempt : current;
  const earlier = shown !== current;

  // The current attempt's feedback: the tab, the tray, the header's chip and the open session's Changes share it.
  const feedback = useTaskFeedbackPage({ client, taskId, task: item, current, version: feedbackVersion, people,
    onShowInDiff: onOpenRun, onShowOnTab: () => latest.current.pickTab("feedback") });
  // Commenting on the branch preview: one window per task, heard from here on every tab.
  const commenting = usePreviewCommenting({ client, taskId, taskKey: item?.key ?? "", servers, fb: feedback, people,
    onOpenItem: (id) => feedback.onDiff.openOnTab(id) });
  const pictures = usePictures(client);
  // Kept while the control is: the Servers section is memoised.
  const serversCommenting = useMemo(() => ({ linkFor: commenting.linkFor, note: <CommentingNote control={commenting} /> }), [commenting]);
  // An earlier attempt's open session: only to read. One value per attempt shown, not one per frame.
  const sessionFeedback = useMemo(() => (earlier
    ? { ...feedback.onDiff, closed: `Attempt ${shown} was set aside: its diff is only to read.`, readOnly: true }
    : feedback.onDiff), [feedback.onDiff, shown, earlier]);
  // A URL naming the current attempt, or one the task never had, says the task alone.
  useEffect(() => {
    if (item && urlAttempt !== undefined && !runId && (urlAttempt === current || !attempts.includes(urlAttempt))) {
      onNavigate?.(openTab, undefined, true);
    }
  }, [item, urlAttempt, runId, current, attempts, openTab, onNavigate]);

  // Phases of the attempt shown, and of the current one, in the order they ran.
  const phases = useMemo(() => phasesOf(item?.runs ?? [], shown), [item, shown]);
  const currentPhases = useMemo(() => phasesOf(item?.runs ?? [], current), [item, current]);

  // The page re-renders on every frame of its stream, agent chatter
  // included: what is worked out from the reads is kept until they change,
  // so the sections memoised on it (Activity, Files) are not redone per frame.
  // One per repository the work changed, in the order they were opened.
  const allPrs = useMemo(() => [...pullRequests].sort((a, b) => a.createdAt.localeCompare(b.createdAt)), [pullRequests]);
  // What each attempt made: its pull requests, findings, files and sessions; the one shown's, and the others' counts.
  const parts = useMemo(() => {
    const ofAttempt = (n: number) => ({
      findings: findings.filter((f) => attemptOfWork(f.runId, byId, current) === n),
      // Every status: ReviewQuestionList folds the answered ones and leaves out the withdrawn.
      questions: questions.filter((q) => attemptOfWork(q.runId, byId, current) === n),
      artifacts: artifacts.filter((a) => attemptOfWork(a.runId, byId, current) === n),
    });
    return {
      prs: allPrs.filter((pr) => prInAttempt(pr, shown, byId, current, item?.source)),
      mine: ofAttempt(shown),
      verifications: verifications.filter((v) => v.attempt === shown),
      others: attempts.filter((n) => n !== shown).map((n) => {
        const theirs = ofAttempt(n);
        return { n, findings: theirs.findings.length, files: fileCount(theirs.artifacts) };
      }),
      // Newest first, the task's conductor above them all, on every attempt.
      sessions: (item?.runs ?? []).filter((r) => attemptOfRun(r, current) === shown)
        .sort((a, b) => Number(isConductor(b)) - Number(isConductor(a)) || b.createdAt.localeCompare(a.createdAt)),
    };
  }, [findings, questions, artifacts, verifications, allPrs, item, byId, attempts, current, shown]);
  const sessionSelector = useCallback((title: ReactNode) => latest.current.selector(title), [parts.sessions]);

  // What the attempt's pull requests heard, for why a fix ran: a few of the ledger's many.
  const prEvents = useMemo(() => {
    const mine = new Set(parts.prs);
    return events.filter((e) => {
      if (!e.eventType.startsWith("pull_request.")) return false;
      const pr = prOfEvent(e, allPrs);
      return pr !== undefined && mine.has(pr);
    });
  }, [events, parts.prs, allPrs]);
  // The pull requests dude is resolving conflicts on now, read from their own events.
  const status = item?.status ?? "";
  const resolving = useMemo(() => new Set(parts.prs.filter((pr) => resolvingConflicts(pr, prEvents, status)).map((pr) => pr.id)),
    [parts.prs, prEvents, status]);
  // Each Run's run.created payload: what it was started for.
  const createdFor = useMemo(() => new Map(events.filter((e) => e.eventType === "run.created" && e.runId)
    .map((e) => [e.runId as string, e.payload])), [events]);
  // Implementers on work to continue that found it done already.
  const nothingAdded = useMemo(() => new Set(events.filter((e) => e.eventType === EventTypes.RunNothingToAdd && e.runId)
    .map((e) => e.runId as string)), [events]);

  // How it stopped, read from the runs and the ledger once per change of them.
  const stopOfTask = useMemo(() => (item ? stopOf(item, events, people) : null), [item, events, people]);
  // Why the attempt shown was set aside, when it was.
  const aside = useMemo<SetAside | null>(() => (item && earlier ? setAsideOf(shown, item.runs, events, people) : null), [item, earlier, shown, events, people]);
  // What the open session's end strip says, if it stopped: the same object
  // while it says the same, so the session (memoised) is not redrawn.
  const keptUntil = recovery?.keptUntil ?? null;
  const canPickUp = Boolean(recovery?.actions.length) && (!item?.owner || item.owner.id === people.you);
  const stoppedOn = stopOfTask?.run?.id ?? null;
  const shownRun = openedRun ?? picked;
  const retried = shownRun ? retriedRun(byId.get(shownRun), item?.runs ?? []) : false;
  // Only ever the current attempt's: what stopped the task is a Run of it.
  const pickUpHere = canPickUp && shownRun !== null && shownRun === stoppedOn;
  // A Run of an earlier attempt, its conductor included, is set aside with it.
  const openStopped = useMemo<StoppedRun | undefined>(
    () => (earlier ? { setAside: "restart", toCurrent: { attempt: current, go: toCurrent } }
      : retried ? { setAside: "retry" }
      : pickUpHere ? { onPickUp: setPickingUp, keptUntil } : undefined),
    [earlier, current, toCurrent, retried, pickUpHere, keptUntil]);
  // Session Abort points at the task's Stop while there is one to use; one value while it says the same.
  const stopKey = item && !earlier && inProgress(item) && !(people.me && notYours(item, people)) ? (item.key ?? "this task") : null;
  const stopFromSession = useMemo(() => (stopKey ? { key: stopKey, open: () => setStopping(true) } : undefined), [stopKey]);

  // Each running phase's plan: the last it wrote, as the transcript has it.
  const plans = useMemo<Plans>(() => {
    const out = new Map<string, { done: number; total: number; current: string | null }>();
    for (const run of phases) {
      if (run.status !== "running") continue;
      let plan: ReturnType<typeof planFrom> = null;
      for (let i = events.length - 1; i >= 0 && !plan; i--) {
        const e = events[i]!;
        if (e.runId === run.id && e.eventType === EventTypes.PlanUpdated) plan = planFrom(e.payload as Record<string, unknown>);
      }
      if (!plan || plan.length === 0) continue;
      const p = planProgress(plan);
      out.set(run.id, { done: p.done, total: p.total, current: p.current?.content ?? null });
    }
    return out;
  }, [phases, events]);

  // The questions that need a person: as the server holds them (#404), each open one put to a person;
  // from the ledger only for a control plane that gives none (it cannot tell one cancelled with its Run).
  const serverQuestions = item?.questions;
  const agentQuestions = useMemo(() => serverQuestions ? openPersonQuestions(serverQuestions, people.names, events) : openAgentQuestions(events),
    [serverQuestions, people.names, events]);
  // A task opens on its Overview, whoever decides it; a URL naming a tab, or a session, opens there.
  const tab = asked ?? "overview";
  // Overview's milestones: Activity's own lines, worked out only while Overview shows.
  const onOverview = tab === "overview";
  const recentLines = useMemo(() => (item && onOverview ? activityLines(events, people, item.runs, allPrs, attempts[0] ?? 1, item.key ?? null, item.source ?? null) : []),
    [item, onOverview, events, people, allPrs, attempts]);

  if (missing) return <NotFound what="task" onBack={onBack} />;
  if (!item) {
    return <div className="centered">{problem ?? <Spinner label="Loading…" />}</div>;
  }

  // The task's conductors, oldest first: Chat shows each conversation in
  // turn, and the latest takes the next message.
  const conductors = [...item.runs].filter(isConductor).sort((a, b) => a.createdAt.localeCompare(b.createdAt));
  const conductor = conductors.at(-1) ?? null;

  // Leaves any open session; the URL is replaced only for a tab change with none open.
  const show = (onTab: string, n: number, replace: boolean) => {
    const next = n === current ? null : n;
    setChosenAttempt(next);
    setTab(onTab);
    if (openedRun) setLeftRun(openedRun);
    const to = { tab: urlTab(onTab), attempt: next !== null && attemptScoped(urlTab(onTab)) ? next : undefined };
    // Only a move the URL will make: a stale one would keep a later visit's tab.
    if (openedRun || to.tab !== openTab || to.attempt !== urlAttempt) setSent(to);
    onNavigate?.(to.tab, to.attempt, replace);
  };
  /** Show attempt `n`: picked in the header, from an empty tab, or the way back to the current one. */
  const pickAttempt = (n: number, onTab: string = tab) => show(onTab, n, false);
  const pickTab = (next: string) => {
    if (next !== tab) show(next, shown, openedRun === undefined);
  };
  latest.current.pickTab = pickTab;
  latest.current.toCurrent = () => pickAttempt(current);

  const started = currentPhases.length > 0;
  // Stop: the header's and the menu's, on the current attempt of a task in progress, whoever decides it.
  const stoppable = !earlier && inProgress(item);
  const refusedStop = people.me ? notYours(item, people) : undefined;
  // Where Deliver is offered, Talk it through is beside it: a task nothing
  // has started, neither delivered nor talked through, on its current
  // attempt (an earlier one is only to read).
  const startable = !earlier && !started && item.decider === "policy" && NOT_STARTED_STATUSES.includes(item.status);
  // Startable but waiting on unmerged work: the ways are refused, with the reason.
  const blocked = startable && openBlockers(relations).length > 0;
  const onStartedAnyway = (how: "deliver" | "talk") => {
    if (how === "talk") pickTab("chat");
    void load();
  };
  // Overview's StartChoice cards offer both then; the header's buttons are for every other tab.
  const startInHeader = startable && tab !== "overview";
  // The pick-up is the current attempt's: an earlier one is only to read. A
  // closed task is picked back up by none of the ways: its notice offers Reopen.
  const stop = stoppedForPickUp(item) && !earlier ? stopOfTask : null;
  const closed = item.status === "aborted" && !!item.resolution;
  // The reader picks it up when it is theirs, or nobody's.
  const yours = !item.owner || (people.you !== null && item.owner.id === people.you);
  const { prs, mine, others, sessions } = parts;
  const visibleFindings = filterFindings(mine.findings, findingStatuses, findingSeverities);
  // Clears the facets first, synchronously, so a finding they hid has a row to scroll to.
  const showFinding = (id: string) => {
    flushSync(() => {
      setFindingStatuses([]);
      setFindingSeverities([]);
    });
    document.querySelector(`[data-finding="${id}"]`)?.scrollIntoView({ block: "center" });
  };
  const owner = item.owner ? (people.byId.get(item.owner.id) ?? item.owner) : null;
  const working = currentPhases.find((r) => r.status === "running");
  // Who drives it, after the status: an earlier attempt's own last decider when known, an
  // ended task's muted, an in-progress task's switch; nothing before it starts.
  let driver: ReactNode = null;
  if (earlier) {
    const decided = item.deciders?.find((d) => d.attempt === shown);
    if (decided) driver = <DriverEnded decider={decided.decider} note={`Last known decider of attempt ${shown}. This attempt is read-only.`} />;
  } else if (["done", "failed", "aborted"].includes(item.status)) {
    driver = <DriverEnded decider={item.decider} />;
  } else if (!NOT_STARTED_STATUSES.includes(item.status)) {
    const ownerName = owner ? firstName(owner.name) : undefined;
    // Deliver's hold before the pull request waits on its owner, under a quiet conductor too.
    const waitingOn = item.decider === "conductor" && !(decidesQuietly(item) && item.awaitingDecision?.point === "before_pull_request") ? "it"
      : yours ? "you" : ownerName ?? "the owner";
    driver = <DriverSwitch
      mode={driverMode(item.decider, conductors.some((r) => !TERMINAL_RUN_STATUSES.includes(r.status)))}
      handedBack={item.handedBack} quiet={decidesQuietly(item)} canSwitch={yours} ownerName={ownerName}
      busy={driverControl.busy} running={working ? runDoer(working) : undefined}
      waiting={item.awaitingDecision ? { point: item.awaitingDecision.point, on: waitingOn } : undefined}
      onSwitch={(to) => void driverControl.change(to)} />;
  }
  // The aside says what serves the task when something does, or could: a
  // project with no servers defined has nothing to say there. Servers are
  // the current attempt's: an earlier one has none to show.
  const showServers = !earlier && Boolean(servers.data && (servers.data.run || servers.data.recipes.length > 0));
  // The one open is the one asked for, else the one picked on first sight
  // (what was running, else the newest).
  const openRun = (openedRun && sessions.some((r) => r.id === openedRun) ? openedRun : undefined)
    ?? (picked && sessions.some((r) => r.id === picked) ? picked : undefined)
    ?? (sessions.find((r) => r.status === "running") ?? sessions[0])?.id;
  if (tab === "sessions" && openRun && openRun !== picked) setPicked(openRun);
  latest.current.selector = (title) => sessionOptions(title, sessions, openRun, onOpenRun);
  const reviewing = phases.some((r) => r.phase === "review" && r.status === "running");
  const othersSaid = (what: "findings" | "files") => others.map((o) => `attempt ${o.n} had ${o[what]}`).join(", ");
  const source = item.source ?? null;
  // A delivery Deliver holds before its pull request for its owner (an adopted branch, Ask me first), or a fix of their feedback from there.
  const held = !earlier && (heldAtGate(item) || sentBackFromGate(item));
  // The held panel's preview: open a running one with commenting; start one the project can make; else nothing.
  const previewServer = commenting.offer.kind === "available" ? commenting.offer.servers[0] : undefined;
  const heldPreview = previewServer ? { kind: "open" as const, open: () => commenting.open(previewServer) }
    : servers.data && !servers.data.run && servers.data.recipes.length > 0
      ? { kind: "start" as const, busy: servers.busy !== null, start: () => void servers.act("*", () => client.startPreview(taskId)) }
      : null;
  // Existing work to review starts at review: no implementer is promised. Work to continue gets one first.
  const continues = source?.mode === "continue";
  const deliverSteps = source === null ? "an implementer, reviewers, a fixer if they find problems, a simplifier, then a pull request"
    : (continues ? "an implementer on the existing work, " : "") + (source.kind === "pr"
      ? `reviewers, a fixer if they find problems, a simplifier, then pull request #${source.number}'s feedback`
      : "reviewers, a fixer if they find problems, a simplifier, then a pull request once you say Open or Draft");
  const commentingNotices = !earlier && commentingNoticeShown(commenting) ? <CommentingNotices control={commenting} /> : null;
  // The delivery parked by the reviewers' open questions: the pull request is held until each is answered or withdrawn.
  const openQuestions = parts.mine.questions.filter((q) => q.status === "open").length;
  const heldByQuestions = !earlier && item.heldByQuestions && openQuestions > 0;

  // An agent's question still open on the current attempt: Overview's one needs-you region.
  const asking = earlier ? undefined : agentQuestions.find((q) => byId.has(q.runId) && attemptOfRun(byId.get(q.runId)!, current) === current);
  const askingRun = asking ? byId.get(asking.runId) : undefined;
  // The question lost with the latest conductor as it failed, while Try again is offered on it (#404).
  const lost = earlier || asking ? null : lostQuestion(recovery, item.questions ?? []);
  const lostTo = lost?.toPerson ? people.names.get(lost.toPerson) ?? null : null;
  const needsYou = asking && tab === "overview" ? (
    <NeedsYou question={asking} run={askingRun}
      who={asking.toName ?? (owner ? owner.name : "a person")}
      onAnswer={() => (askingRun && isConductor(askingRun) ? pickTab("chat") : onOpenRun(asking.runId))} />
  ) : lost && tab === "overview" ? (
    <LostAsker lost={lost} who={lostTo ? firstName(lostTo) : owner ? firstName(owner.name) : "The person"}
      retry={yours ? () => client.retryConductor(item.id) : undefined} onRetried={() => void load()} />
  ) : null;
  // Every notice the task has now, in one place: above the tabs, and on Overview above its figures.
  // The pull request waits on a person's GitHub: their card, where an escalation's panel is.
  const credentialWait = !earlier ? item.credentialWait ?? null : null;
  const notices = needsYou || credentialWait || item.escalation || stop || aside || problem || blocked || held || heldByQuestions || commentingNotices || lifecycle.notice || lifecycle.problem || (!earlier && stalledForOwner(item.runs).length > 0) ? (
    <div className="taskNotices" data-testid="task-notices">
      {needsYou}
      {credentialWait ? <CredentialWaitPanel client={client} taskId={taskId} wait={credentialWait} people={people} onChanged={() => void load()} /> : null}
      {aside ? <EarlierBar attempt={shown} current={current} aside={aside} onCurrent={() => pickAttempt(current)} /> : null}
      {!earlier ? lifecycle.notice : null}
      {lifecycle.problem ? <Callout tone="danger" data-testid="lifecycle-problem">{lifecycle.problem}</Callout> : null}
      {blocked && relations ? <BlockedNotice client={client} taskId={taskId} relations={relations} you={people.you} onChanged={reloadRelations} /> : null}
      {held ? (
        <HeldPanel client={client} task={item} you={people.you} runs={phases} findings={mine.findings}
          verification={parts.verifications.find((v) => !v.stale) ?? null} feedback={feedback.items}
          preview={heldPreview}
          onFindings={() => pickTab("findings")} onFiles={() => pickTab("files")} onFeedback={() => pickTab("feedback")}
          onChanges={(repo) => {
            const run = phases.find((r) => r.status === "completed" && r.heads && repo in r.heads);
            if (run) onOpenRun(run.id);
          }}
          onDone={() => void load()} />
      ) : null}
      {heldByQuestions ? (
        <Callout tone="attention" data-testid="questions-hold">
          <div className="escalation">
            <p>
              <strong>{openQuestions === 1 ? "A reviewer's question holds" : `${openQuestions} reviewers' questions hold`} the pull request.</strong>{" "}
              {yours ? "Answer or withdraw each on Findings" : `Waiting for ${owner ? firstName(owner.name) : "the owner"} to answer or withdraw each`}
              {item.decider === "conductor" ? ", or the conductor answers what it can establish" : ""}; then delivery goes on.
            </p>
            {tab !== "findings" ? (
              <div className="escalationActions">
                <Button size="sm" variant="secondary" onClick={() => pickTab("findings")} data-testid="questions-hold-open">Show the questions</Button>
              </div>
            ) : null}
          </div>
        </Callout>
      ) : null}
      {item.escalation && !earlier ? (
        <EscalationPanel client={client} findings={mine.findings} task={{ ...item, escalation: item.escalation }} you={people.you}
          youAdmin={people.me?.role === "admin"} onOpenRun={onOpenRun} onDecided={() => void load()} />
      ) : null}
      {!earlier && !item.escalation ? stalledForOwner(item.runs).map((r) => (
        <StalledPanel key={r.id} client={client} run={{ ...r, stalled: r.stalled! }} owner={item.owner} you={people.you}
          onOpenRun={onOpenRun} onDone={() => void load()} />
      )) : null}
      {stop ? (
        <StoppedNotice task={item} stop={stop} options={recovery} owner={owner?.name ?? null} you={yours}
          pullRequests={openPrs} onOpenRun={onOpenRun} onChoose={setPickingUp} />
      ) : null}
      {problem ? <Callout tone="danger">{problem}</Callout> : null}
      {commentingNotices}
    </div>
  ) : null;

  // -- Overview's parts, from the same reads as the rest of the page ----------
  // In Running now's place before work starts: the two ways to start, blocked, planning, or not started.
  const overviewIdle = phases.length > 0 ? null : blocked ? (
    <div data-testid="pipeline-blocked">
      <EmptyState compact icon="lock" title="Waiting on its blockers"
        description="Nothing starts until what it waits on is merged. A person can start it anyway; an agent can't." />
    </div>
  ) : startable ? (
    <>
    <OwnerGithubWarning client={client} owner={owner} people={people} />
    <StartChoice data-testid="start-choice" options={[
      { id: "talk", icon: "message", title: "Talk it through",
        description: "The conductor reads the task and the code, asks what it needs, proposes a plan, and starts the agents when you agree.",
        points: ["Nothing is built until you agree", "It asks you before the pull request"],
        foot: "The conductor, in Chat",
        action: <Button size="sm" onClick={() => void talk()} disabled={delivering} data-testid="start-talk">Talk it through</Button> },
      { id: "deliver", icon: "zap", title: "Deliver",
        description: `The automatic pipeline: ${deliverSteps}. Nobody needs to be here.`,
        points: ["Stops only on a question or an escalation", "You can write in Chat later and take over"],
        foot: "The project's pipeline",
        action: <Button size="sm" onClick={() => void deliver()} disabled={delivering} data-testid="start-deliver">Deliver</Button> },
    ]} />
    </>
  ) : item.decider === "conductor" && !earlier ? (
    sessions.some((r) => isConductor(r) && !TERMINAL_RUN_STATUSES.includes(r.status)) ? null : (
      <EmptyState compact icon="conductor" title="Planning with the conductor"
        description="Nothing is built until the conductor and you agree: talk it through in Chat." />
    )
  ) : (
    <EmptyState compact icon="git-pr" title="Not started"
      description={source === null ? "Deliver runs an implementer, reviewers, a fixer if they find problems, a simplifier, and opens a pull request."
        : `Deliver runs ${deliverSteps}.`} />
  );
  // Nothing at work: what it waits on, from the recorded state alone.
  const waitingWords = earlier ? `Attempt ${shown} was set aside: nothing in it runs again, and its records are only to read.`
    : asking ? `Waiting on ${asking.toName ?? (owner ? firstName(owner.name) : "a person")} to answer.`
    : item.escalation ? item.escalation.holder === "conductor" ? "With the conductor, above. You can override its decision." : "Waiting on a person's decision, above."
    : held ? "Held before the pull request, above."
    : item.status === "review" ? (prs.length > 0 ? "Nothing is running: the pull request waits on its review and checks." : "Nothing is running: the work waits to be read.")
    : item.status === "done" ? "Done: nothing runs." : ["failed", "aborted"].includes(item.status) ? "Stopped: nothing runs."
    : item.awaitingDecision ? "Waiting on a decision."
    : "No agent is at work right now.";
  // The branch, per repository the attempt's sessions committed to: its name, the pull request's base, the last head recorded.
  const branches = (() => {
    const out = new Map<string, { repository: string; branch: string; target: string | null; head: string | null; at: string }>();
    for (const r of sessions) {
      for (const [repo, sha] of Object.entries(r.heads ?? {})) {
        const pr = prs.find((x) => x.repositoryName === repo || x.repositoryName.endsWith(`/${repo}`));
        const was = out.get(repo);
        if (!was || r.createdAt > was.at) out.set(repo, { repository: repo, branch: r.branch ?? pr?.headBranch ?? "", target: pr?.baseBranch ?? null, head: sha, at: r.createdAt });
      }
    }
    return [...out.values()].filter((b) => b.branch).map(({ at: _at, ...b }) => b);
  })();
  // The attempt's pull requests, as the rail drew them: read-only on an earlier attempt.
  const prPanels = prs.map((pr) => earlier ? (
    // An earlier attempt's pull request is only to read: no Merge, no requests.
    <PullRequestPanel key={pr.id} pr={pr} data-testid="pr-panel" data-pr={pr.id}
      // Recovery never closes the adopted pull request, so its close is never read as Start over's.
      note={isAdoptedPr(pr, source) ? <span data-testid="pr-adopted-note">{ADOPTED_PR_NOTE}</span>
        : pr.state === "closed" && aside?.at ? <ClosedNote pr={pr} events={events} at={aside.at} by={aside.by} attempt={shown} taskId={taskId} /> : undefined}
      actions={<LinkButton href={pr.url}>Open on GitHub</LinkButton>} />
  ) : (
    <PullRequestActions key={pr.id} client={client} pr={pr} defaultMethod={mergeMethod} onChanged={() => void load()}
      // Until people load, not refused: the owner or an admin sees no flash of disabled buttons; the orchestrator still refuses.
      resolving={resolving.has(pr.id)} waitingFor={yours ? undefined : owner?.name} notAllowed={people.me ? notYours(item, people) : undefined}
      feedbackHolds={feedback.loaded ? feedback.blocking : undefined} onShowFeedback={() => pickTab("feedback")}>
      {(actions) => (
        <PullRequestPanel pr={pr} data-testid="pr-panel" data-pr={pr.id}
          factActions={actions.facts} factUnder={actions.under} conflict={actions.conflict}
          note={isAdoptedPr(pr, source) ? <><span data-testid="pr-adopted-note">{ADOPTED_PR_NOTE}</span>{actions.note ? <><br />{actions.note}</> : null}</> : actions.note}
          diagnosticAction={<a href={formatPlace({ view: "orgSettings", page: "github" })}>GitHub settings</a>}
          actions={
            <>
              {actions.merge}
              <LinkButton href={pr.url}>Open on GitHub</LinkButton>
            </>
          } />
      )}
    </PullRequestActions>
  ));
  // The newest few of Activity's own lines, of the attempt shown (and the task's own, attempt-less ones).
  const milestones = recentLines.filter((l) => !many || l.attempt === null || l.attempt === shown).slice(0, 4);
  const goalAndCriteria = (
    <div className="taskMain">
      {item.goal ? (
        <section className="taskBlock" aria-label="Goal">
          <h3 className="ds-label">Goal</h3>
          <div className="taskGoal">
            {/* Written in Markdown in the task dialog: shown as its preview showed it. */}
            <Markdown data-testid="overview-goal" source={item.goal} breaks unmeasured attachmentImage={taskImages.attachmentImage} />
          </div>
        </section>
      ) : <p className="muted">No goal written.</p>}
      {item.origin ? <TaskOrigin origin={item.origin} names={(id) => people.byId.get(id) ?? null} /> : null}
      {item.acceptanceCriteria.length > 0 ? (
        <section className="taskBlock" aria-label="Acceptance criteria">
          <h3 className="ds-label">Acceptance criteria</h3>
          <ul aria-label="Acceptance criteria" className="taskGoal taskCriteria">
            {item.acceptanceCriteria.map((c, i) => (
              <li key={i}><Markdown data-testid="overview-criterion" source={c} breaks unmeasured attachmentImage={taskImages.attachmentImage} /></li>
            ))}
          </ul>
        </section>
      ) : null}
      {taskImages.viewer}
    </div>
  );
  const pipeline = phases.length > 0 || prs.length > 0 ? (
    <StepList data-testid="pipeline">
      {phases.map((run, index) => (
        <PhaseStep key={run.id} run={run} plan={plans.get(run.id)} why={whyItRan(run, index, phases, findings, prEvents, createdFor.get(run.id))}
          nothingAdded={nothingAdded.has(run.id)}
          findings={findings.filter((f) => f.runId === run.id)} onOpen={() => onOpenRun(run.id)} />
      ))}
      {prs.map((pr) => (
        <PullRequestStep key={pr.id} pr={pr} named={prs.length > 1} adopted={isAdoptedPr(pr, source)} />
      ))}
    </StepList>
  ) : <p className="muted">No pipeline has started{many ? ` in attempt ${shown}` : ""}.</p>;
  const serversAndFacts = (
    <div className="overviewFacts">
      <section className="taskBlock" aria-label="This task">
        <h3 className="ds-label">This task</h3>
        <KeyValueList data-testid="task-facts" items={[
          ...(owner ? [{ label: "Owner", value: owner.name }] : []),
          // Filed from a chat thread: where, linked to it.
          ...(item.origin ? [{ label: "From", value: <OriginLine origin={item.origin} testId="task-origin" /> }] : []),
          // Existing work it took over: GitHub's pull request (linked once recorded) or the branch, and its base.
          ...(source ? [{ label: "Starts from", value: <span data-testid="task-source-fact">
            <SourceLine source={source} href={allPrs.find((pr) => isAdoptedPr(pr, source))?.url} />
            <span data-testid="task-source-mode-fact"> · {continues ? "Continue the work" : "Review it as is"}</span></span> }] : []),
          // A task never started over names no attempt anywhere.
          ...(many ? [{ label: "Attempt", value: String(shown) }] : []),
        ]} />
        {/* Under the owner: a task whose pull request would wait on them, until it has one or already waits. */}
        {!earlier && !credentialWait && prs.length === 0 && !["done", "failed", "aborted"].includes(item.status)
          ? <OwnerGithubWarning client={client} owner={owner} people={people} /> : null}
        {!earlier ? <BeforePullRequestControl client={client} task={item} you={people.you} onChanged={() => void load()} /> : null}
        {!earlier ? <AutoPreviewControl client={client} task={item} onChanged={() => void load()} /> : null}
      </section>
      <TaskMachineRaises client={client} task={item} by={firstName(people.names.get(people.you ?? "") ?? "you")} onChanged={reload} />
      {showServers ? (
        <ServersAside client={client} taskId={taskId} servers={servers} onAll={() => pickTab("servers")} linkFor={commenting.linkFor}
          commentingOff={commenting.offer.kind === "unavailable" ? <CommentingUnavailable reason={commenting.offer.reason} /> : null} />
      ) : <p className="muted">{earlier ? "Servers are the current attempt's." : "Nothing serves this branch."}</p>}
    </div>
  );

  return (
    // On Sessions the page holds still and the session scrolls inside it.
    <div className={tab === "sessions" || tab === "chat" || tab === "changes" ? "screen taskScreen fixed" : "screen taskScreen"} data-testid="task-screen" data-attempt={shown}>
      <header className="taskTop">
        <div className="taskCrumbs">{breadcrumb}</div>
        <span className="taskTopActions">
          {blocked && relations ? (
            <TaskStartGate client={client} taskId={taskId} taskKey={item.key ?? "This task"} relations={relations} you={people.you}
              onStarted={onStartedAnyway} onChanged={reloadRelations} />
          ) : startInHeader ? (
            <>
              {/* Two equal ways to start, chosen each time: neither is the default. */}
              <Button variant={START_VARIANT} leadingIcon="message" onClick={() => void talk()} disabled={delivering} data-testid="talk" data-variant={START_VARIANT}>
                Talk it through
              </Button>
              <Button variant={START_VARIANT} leadingIcon="zap" onClick={() => void deliver()} disabled={delivering} data-testid="deliver" data-variant={START_VARIANT}>
                {delivering ? "Starting…" : "Deliver"}
              </Button>
            </>
          ) : null}
          {/* Work that changed no code ends waiting to be read, with no PR to merge. */}
          {!earlier && item.status === "review" && prs.length === 0 && started && currentPhases.every((r) => TERMINAL_RUN_STATUSES.includes(r.status)) ? (
            <Button variant="primary" leadingIcon="check" data-testid="mark-done"
              onClick={() => void client.markDone(taskId).then(() => load(), (err: unknown) => setProblem(err instanceof ApiError ? err.message : "Could not mark it done."))}>
              Mark done
            </Button>
          ) : null}
          {stoppable ? <StopButton onStop={() => setStopping(true)} notYours={refusedStop} /> : null}
          <Button variant="quiet" leadingIcon="edit" onClick={() => setEditing(true)} data-testid="edit-task">
            Edit
          </Button>
          {!earlier ? <TaskMenu items={stoppable ? [stopMenuItem(() => setStopping(true), refusedStop), ...lifecycle.items] : lifecycle.items} /> : null}
        </span>
      </header>

      <div className="taskHead" data-testid="task-header">
        <div className="taskHeadMain">
          <h1 className="taskTitle">{item.title}</h1>
          <div className="taskMeta">
            {/* The task's status, or on an earlier attempt how that attempt ended. */}
            <StatusMark {...attemptMark(item, shown, current)} {...(credentialWait && shown === current ? { label: credentialLabel(credentialWait, people.you) } : {})}
              size="sm" data-testid="header-status" />
            {!earlier ? lifecycle.marks : null}
            {driver}
            {!earlier ? <MergeHoldChip count={feedback.blocking} beforePR={held} onOpen={() => pickTab("feedback")} /> : null}
            {prs.map((pr) => (
              <PrChip key={pr.id} pr={pr} data-testid="pr-link" />
            ))}
            {item.key ? <span className="ds-mono" title={item.id}>{item.key}</span> : null}
            {item.origin ? <OriginLine origin={item.origin} testId="task-header-origin" /> : null}
            {many ? (
              <AttemptPicker client={client} taskId={taskId} item={item} byId={byId} attempts={attempts} prs={allPrs} events={events} people={people}
                value={shown} onChange={(n) => pickAttempt(n)} />
            ) : null}
            {phases[0]?.branch ? <span className="ds-mono" data-testid="branch">{phases[0].branch}</span> : null}
            <span>created {ago(item.createdAt)} ago</span>
          </div>
        </div>
        <div className="taskPeople">
          {owner ? (
            <PersonLine person={owner} size={56} {...(working ? { agent: working.role ?? DEFAULT_RUN_ROLE, live: true } : {})}
              detail={working ? `Owner · ${firstName(owner.name)}'s ${runDoer(working)} is working` : "Owner"} />
          ) : null}
          <OwnerSelect client={client} task={item} onChanged={() => void load()} onProblem={setProblem} />
        </div>
      </div>

      <DriverConfirmation control={driverControl} />
      {driverControl.problem ? <Callout tone="danger" data-testid="driver-problem">{driverControl.problem}</Callout> : null}
      {tab !== "overview" ? notices : null}

      {editing ? (
        <TaskDialog client={client} projectId={item.projectId} onClose={() => setEditing(false)} existing={existingTask(item, started, people.you)} onSaved={() => void load()} />
      ) : null}
      {lifecycle.dialogs}
      {stopping ? (
        <StopDialog client={client} task={item} attempt={current} live={live} pullRequests={openPrs}
          onClose={() => setStopping(false)}
          onDone={() => {
            setStopping(false);
            void load();
          }} />
      ) : null}
      {pickingUp && stop && recovery ? (
        <PickUpDialog client={client} task={item} stop={stop} options={recovery} initial={pickingUp} pullRequests={openPrs}
          onEdit={() => {
            setPickingUp(null);
            setEditing(true);
          }}
          onClose={() => setPickingUp(null)}
          onDone={(action) => {
            setPickingUp(null);
            void load();
            // A resume goes on in the session that stopped; the rest start new ones.
            if (action === "resume" && stop.run) onOpenRun(stop.run.id);
          }} />
      ) : null}

      <Tabs value={tab} onValueChange={pickTab} fill className="taskTabs">
        <TabList aria-label="Task" className="tabsInset">
          <Tab value="overview">Overview</Tab>
          <Tab value="changes" tooltip={many ? <>Attempt {shown}'s changes</> : undefined}>Changes</Tab>
          <Tab value="chat">Chat</Tab>
          <Tab value="findings" count={mine.findings.length > 0 ? mine.findings.length : undefined}
            tooltip={many ? <>Attempt {shown}'s findings; {othersSaid("findings")}</> : undefined}>Findings</Tab>
          <Tab value="sessions" count={sessions.length > 0 ? sessions.length : undefined}
            tooltip={many ? <>Attempt {shown}'s sessions</> : undefined}>Sessions</Tab>
          <Tab value="feedback" count={!earlier && feedback.blocking > 0 ? feedback.blocking : undefined}
            tooltip={!earlier && feedback.blocking > 0 ? `${plural(feedback.blocking, "item")} not yet handled: they hold the merge`
              : many ? `Attempt ${shown}'s feedback` : undefined}>Feedback</Tab>
          <Tab value="files" count={mine.artifacts.length > 0 ? fileCount(mine.artifacts) : undefined}
            tooltip={many ? <>Attempt {shown}'s files; {othersSaid("files")}</> : undefined}>Files</Tab>
          <Tab value="servers" {...serversTab(servers.data)}>Servers</Tab>
          <Tab value="activity" tooltip={many ? "Every attempt" : undefined}>Activity</Tab>
        </TabList>

        <TabPanel value="changes" fill>
          <ChangesTab key={`${taskId}:${shown}`} client={client} taskId={taskId} attempt={shown} current={current} runs={sessions} version={version} runDiffs={runDiffs}
            fb={sessionFeedback} you={people.you} onOpenRunChanges={(id) => feedback.showInDiff(id, "")} />
        </TabPanel>

        <TabPanel value="chat" fill>
          <ChatSection client={client} task={item} conductorId={conductor?.id ?? null}
            earlier={conductors.slice(0, -1).map((r) => ({ id: r.id, status: r.status, attempt: r.attempt }))} ledgers={endedLedgers}
            findings={findings} pullRequests={pullRequests}
            events={events} owner={sessionTask} version={version} onSent={reload} onOpenRun={onOpenRun} onBack={onBack}
            recovery={recovery} canRetry={yours && !earlier}
            driverControl={driverControl} canSwitchDriver={yours && !earlier} />
        </TabPanel>

        <TabPanel value="overview">
          <TaskOverview client={client} taskId={taskId} version={version} notices={notices}
            many={many} shown={shown} current={current} earlier={earlier}
            live={!earlier && item.status === "running"} done={["done", "failed", "aborted"].includes(item.status)}
            runs={sessions} events={events} onOpenRun={onOpenRun}
            openFindings={mine.findings.filter((f) => f.status === "open").length}
            feedbackHolds={!earlier && feedback.loaded ? feedback.blocking : undefined}
            idle={overviewIdle} waiting={waitingWords}
            branches={branches} onChanges={() => pickTab("changes")}
            pullRequests={prs.length > 0 ? prPanels : null} prCount={prs.length}
            milestones={milestones} onActivity={() => pickTab("activity")}
            goal={goalAndCriteria} criteria={item.acceptanceCriteria.length}
            relations={relations && item.key ? (
              <TaskRelationsSection client={client} taskId={taskId} taskKey={item.key} relations={relations} tree={tree ?? []}
                here={{ projectId: item.projectId, epicId: item.epicId ?? null }} onChanged={reloadRelations} onOpen={onOpenTask} />
            ) : null}
            relationCount={relations ? relations.blockedBy.length + relations.blocks.length + relations.related.length : null}
            pipeline={pipeline} pipelineMeta={many ? `attempt ${shown} of ${attempts.length}` : phases.length > 0 ? plural(phases.length, "step") : "not started"}
            servers={serversAndFacts}
            open={overviewOpen} onOpenChange={(id, o) => setOverviewOpen((was) => {
              const next = new Set(was);
              if (o) next.add(id); else next.delete(id);
              return next;
            })} />
        </TabPanel>

        <TabPanel value="findings" className="railPanel">
          <PageWithRail rail={<PageRail aria-label="Finding filters and review facts">
            <PageRailBlock label="Status"><FacetList label="Finding status" value={findingStatuses} onValueChange={setFindingStatuses}
              options={withCounts(FINDING_STATUSES.map((s) => ({ value: s, label: FINDING_STATUS_SPECS[s].label })), mine.findings, (f) => f.status)} /></PageRailBlock>
            <PageRailBlock label="Severity"><FacetList label="Finding severity" value={findingSeverities} onValueChange={setFindingSeverities}
              options={withCounts(FINDING_SEVERITIES.map((s) => ({ value: s, label: FINDING_SEVERITY_SPECS[s].label })), mine.findings, (f) => f.severity)} /></PageRailBlock>
            <PageRailBlock label="Reviewers">
              {/* Reviews sharing a label are told apart by their own status and elapsed time. */}
              <KeyValueList data-testid="reviewers" items={phases.filter((r) => r.phase === "review").map((r) => ({ label: runLabel(r), value: (
                <Button size="sm" variant="quiet" data-testid="reviewer" data-run={r.id} title={`Open ${runLabel(r)}`} onClick={() => onOpenRun(r.id)}>
                  <StatusMark status={runStatusShown(r)} label={runStatusLabel(r)} size="sm" />
                  {r.startedAt ? <> · <Duration since={r.startedAt} until={r.endedAt} live={r.status === "running"} tone="muted" /></> : null}
                </Button>
              ) }))} />
              {/* The reviewers' fixes: a fix the tester or a pull request's feedback sent is not one. */}
              <KeyValueList items={[{ label: "Fix runs", value: String(phases.filter((r) => r.phase === "fix" && fixFor(r, phases, findings, prEvents, createdFor.get(r.id)) === "review").length) }]} />
              <p className="muted">Counts cover every finding in this attempt, before filters.</p></PageRailBlock>
          </PageRail>}><div className="taskPane">
            <VerificationSection client={client} verifications={parts.verifications} artifacts={mine.artifacts} onOpenRun={onOpenRun} />
            <ReviewQuestionList data-testid="review-questions" questions={mine.questions.map((q) => {
              const about = q.findingId ? findings.find((f) => f.id === q.findingId) : undefined;
              return { ...q, answer: q.answer ?? undefined,
                answeredBy: { kind: q.answeredBy === "conductor" ? "conductor" as const : "person" as const },
                about: about ? (
                  <Button size="sm" variant="quiet" data-testid="review-question-about" title={`Show ${about.title}`}
                    onClick={() => showFinding(about.id)}>{about.title}</Button>
                ) : undefined };
            })}
              openLabel={closed ? "unanswered when it closed" : undefined}
              // Earlier attempts and closed tasks are only to read; the API refuses anyone but the owner.
              {...(!earlier && !closed ? {
                onAnswer: async (id: string, answer: string) => { await client.answerReviewQuestion(id, answer); reload(); },
                onWithdraw: async (id: string, reason: string) => { await client.withdrawReviewQuestion(id, reason); reload(); },
                notAllowed: yours || people.you === null ? undefined : `Only ${owner ? firstName(owner.name) : "the task's owner"}, its owner, answers its reviewers' questions.`,
              } : {})} />
            {mine.findings.length > 0 && visibleFindings.length === 0 ? (
              <EmptyState compact icon="check" title="No matching findings" description="Clear a status or severity filter to show more findings." />
            ) : visibleFindings.length > 0 ? (
            <FindingGroup data-testid="findings" findings={visibleFindings}
              renderRow={(f) => (
                <FindingRow key={f.id} data-testid="finding" data-finding={f.id} data-status={f.status} severity={f.severity} status={f.status}
                  category={f.topic ? `${f.category} · ${f.topic}` : f.category} title={f.title} file={f.file} line={f.line} description={f.description}
                  acceptance={f.acceptance ?? undefined} suggestedFix={f.suggestedFix} resolutionNote={f.resolutionNote} statusLabel={findingStatusLabel(f)} fixAttempts={f.fixAttempts}
                  fixedIn={f.resolvedByRunId ? resolvedIn(item, f.resolvedByRunId, onOpenRun) : undefined} />
              )} />
          ) : many ? (
            <Elsewhere icon="check" title={`No findings in attempt ${shown}${reviewing ? " yet" : ""}`}
              description={reviewing ? "Its reviewers are still at work." : phases.some((r) => r.phase === "review") ? "Its reviewers raised nothing." : "Reviewers report here once its review starts."}
              others={others.map((o) => ({ n: o.n, count: o.findings }))} what="finding" onAttempt={(n) => pickAttempt(n)} />
          ) : (
            <EmptyState compact icon="check" title="No findings" description={started ? "The reviewers raised nothing, yet." : "Reviewers report here once delivery starts."} />
          )}
          </div></PageWithRail>
        </TabPanel>

        <TabPanel value="sessions" fill>
          {sessions.length > 0 ? (
            <div className="taskSessions">
              {openRun ? (
                <FeedbackProvider value={sessionFeedback}><SessionPickerState key={openRun}>
                  <RunScreen client={client} runId={openRun} onBack={onBack} task={sessionTask} onOpenServers={openServers}
                    stopped={openStopped} titleSelector={sessionSelector} stopTask={stopFromSession} />
                </SessionPickerState></FeedbackProvider>
              ) : null}
            </div>
          ) : (
            <div className="taskPane">
              <EmptyState compact icon="agent" title="No sessions yet" description="Each agent that works on the task has a session here, with its conversation." />
            </div>
          )}
        </TabPanel>

        <TabPanel value="feedback" className="railPanel">
          {earlier ? (
            <EarlierFeedbackTab client={client} task={item} fb={feedback} shown={shown} current={current} version={feedbackVersion} onCurrent={() => pickAttempt(current)} />
          ) : (
            <FeedbackTab task={item} fb={feedback} items={feedback.items} loaded={feedback.loaded} problem={feedback.problem} earlier={false} shown={shown} current={current} onCurrent={() => pickAttempt(current)}
              onStopped={stop && canPickUp && recovery ? () => setPickingUp(recovery.actions[0] ?? "retry") : undefined}
              picture={pictures} preview={{ show: commenting.show, canShow: commenting.canShow, openPage: commenting.openPage, wayIn: <PreviewWayIn control={commenting} /> }} />
          )}
        </TabPanel>

        <TabPanel value="files" className="railPanel">
          {mine.artifacts.length > 0 ? (
             <FilesSection key={shown} client={client} taskId={taskId} taskKey={item.key} artifacts={mine.artifacts} runs={item.runs} onOpenRun={onOpenRun} />
          ) : many ? (
            <Elsewhere icon="file" title={`No files in attempt ${shown}${earlier ? "" : " yet"}`}
              description="What its agents save — notes, screenshots, reports, recordings — shows here."
              others={others.map((o) => ({ n: o.n, count: o.files }))} what="file" onAttempt={(n) => pickAttempt(n)} />
          ) : (
            <EmptyState compact icon="file" title="No files yet" description="What the agents save — notes, screenshots, reports, recordings — shows here." />
          )}
        </TabPanel>

        <TabPanel value="servers" className="railPanel">
          <ServersSection client={client} servers={servers} taskId={taskId} commenting={serversCommenting} />
        </TabPanel>

        <TabPanel value="activity" className="railPanel">
          <Activity events={events} people={people} runs={item.runs} prs={allPrs} source={source} current={current} many={many} shown={shown} taskKey={item.key ?? null}
            onOpenRun={onOpenRun} onShow={(n, t) => pickAttempt(n, t)} />
        </TabPanel>
      </Tabs>
      {/* The reader's drafts on the current attempt, on every tab while there are some. */}
      {feedback.drafts.length > 0 ? (
        <FeedbackTray client={client} task={item} fb={feedback} current={current} prs={allPrs.filter((pr) => prInAttempt(pr, current, byId, current, source))}
          openBlockers={relations ? openBlockers(relations).length : 0}
          refusedHere={earlier && tab === "changes" ? `Attempt ${shown} is read-only. Return to the current attempt to submit; your drafts are kept.` : undefined} />
      ) : null}
    </div>
  );
}

/**
 * The page's attempt, in the header before its branch: a `Select` whose
 * options say, besides the number, how each ended (its mark), "current" or
 * "set aside", and under it in the list when it started or was set aside
 * and how, its branch, its pull requests and what it cost.
 */
function AttemptPicker({ client, taskId, item, byId, attempts, prs, events, people, value, onChange }: {
  client: ApiClient; taskId: string; item: TaskDetail; byId: RunsById; attempts: readonly number[]; prs: readonly PullRequest[];
  events: readonly PersistedEvent[]; people: People; value: number; onChange: (n: number) => void;
}) {
  // What each attempt cost: its Runs' costs, from one read of the task's
  // each time the list opens; nothing else on the page needs them.
  const [costs, setCosts] = useState<ReadonlyMap<string, number>>(new Map());
  const reads = useRef(0);
  const readCosts = (open: boolean) => {
    if (!open) return;
    const seq = ++reads.current;
    void client.taskMetrics(taskId).then((m) => seq === reads.current && setCosts(new Map(m.runs.map((r) => [r.id, r.cost.totalUsd]))), () => {});
  };
  const current = attempts[0]!;
  const options = useMemo(() => {
    const starts = attemptStarts(item.runs);
    return attempts.map((n) => {
      const runs = item.runs.filter((r) => r.kind !== "preview" && r.attempt === n);
      const started = starts.get(n);
      const aside = n === current ? null : setAsideOf(n, item.runs, events, people);
      const branch = runs.find((r) => r.branch)?.branch;
      const mine = prs.filter((pr) => prInAttempt(pr, n, byId, current, item.source));
      const cost = runs.reduce((sum, r) => sum + (costs.get(r.id) ?? 0), 0);
      return {
        value: String(n),
        label: <span className="attemptPickLabel"><StatusMark {...attemptMark(item, n, current)} size="sm" iconOnly />Attempt {n}</span>,
        meta: n === current ? "current" : "set aside",
        description: (
          <>
            {aside ? <>{aside.at ? <>Set aside {ago(aside.at)} ago</> : "Set aside"}{aside.how ? ` · ${aside.how}` : ""}</>
              : started ? <>Started {ago(started)} ago</> : "Not started"}
            {branch ? <> · <span className="ds-mono">{branch}</span></> : null}
            {mine.length > 0 ? <> · {mine.map((pr) => `PR #${pr.number} ${pr.state}`).join(", ")}</> : null}
            {costs.size > 0 ? <> · {formatUsd(cost)}</> : null}
          </>
        ),
      };
    });
  }, [attempts, item, byId, prs, events, people, costs, current]);
  return (
    <Select<string> size="sm" aria-label="Attempt" value={String(value)} onValueChange={(v) => onChange(Number(v))} onOpenChange={readCosts}
      options={options} className="attemptPicker" data-testid="attempt-picker"
      footer="The whole page shows the attempt chosen. Activity always shows every attempt." />
  );
}

/**
 * On an earlier attempt, in the escalation's place: who set it aside,
 * when, their note, how it had ended, and the way to the current one.
 * Neutral: nothing is wrong and nobody is needed.
 */
function EarlierBar({ attempt, current, aside, onCurrent }: { attempt: number; current: number; aside: SetAside; onCurrent: () => void }) {
  return (
    <Callout tone="neutral" data-testid="earlier-bar">
      <div className="escalation">
        <p>
          <strong>Attempt {attempt} was set aside</strong>
          {aside.at ? <> {ago(aside.at)} ago</> : null}
          {aside.by ? <>, when <b>{aside.by}</b> started over</> : null}
          {aside.note ? <>: “{aside.note}”</> : "."}
        </p>
        <p className="earlierSecond">
          {aside.how ? `It had ${aside.how}. ` : null}What it left is here to read; nothing in it can be merged, resumed or steered.{" "}
          <Button size="sm" variant="secondary" trailingIcon="arrow-right" onClick={onCurrent} data-testid="go-current">
            Go to attempt {current} (current)
          </Button>
        </p>
      </div>
    </Callout>
  );
}

/**
 * Under an earlier attempt's closed pull request: dude closed it when the
 * task was started over, or, closed before that (by someone on GitHub),
 * only that it is closed and when the attempt was set aside.
 */
function ClosedNote({ pr, events, at, by, attempt, taskId }: {
  pr: PullRequest; events: readonly PersistedEvent[]; at: string; by: string | null; attempt: number; taskId: string;
}) {
  const closedAt = closedAtStartOver(pr, events, at);
  if (closedAt) return <>Closed by {dudeName(taskId)} {ago(closedAt)} ago, when {by ? firstName(by) : "someone"} started over.</>;
  return <>Closed. Attempt {attempt} was set aside {ago(at)} ago.</>;
}

/** An empty tab of one attempt, and every other attempt that had some, each a way there. */
function Elsewhere({ icon, title, description, others, what, onAttempt }: {
  icon: IconName; title: string; description: string; others: ReadonlyArray<{ n: number; count: number }>;
  what: string; onAttempt: (n: number) => void;
}) {
  return (
    <EmptyState compact icon={icon} title={title}
      description={
        <>
          {description}
          {others.filter((o) => o.count > 0).map((o) => (
            <span key={o.n} className="elsewhere" data-testid="elsewhere" data-attempt={o.n}>
              Attempt {o.n} had {plural(o.count, what)}.{" "}
              <Button size="sm" variant="quiet" trailingIcon="arrow-right" onClick={() => onAttempt(o.n)}>Show attempt {o.n}'s</Button>
            </span>
          ))}
        </>
      } />
  );
}

interface SessionPickerOpen { readonly open: boolean; readonly onOpenChange: (open: boolean) => void }
const SessionPickerContext = createContext<SessionPickerOpen>({ open: false, onOpenChange: () => {} });

// Holds the picker's open state above RunScreen, which remounts the selector once its run loads.
// A toggle re-renders this and SessionPicker only: `children` keeps its identity, so the memoised
// RunScreen and its transcript are skipped. Keyed by the session and unmounted with the Sessions
// tab, so another session or tab closes it.
function SessionPickerState({ children }: { children: ReactNode }) {
  const [open, onOpenChange] = useState(false);
  const value = useMemo(() => ({ open, onOpenChange }), [open]);
  return <SessionPickerContext.Provider value={value}>{children}</SessionPickerContext.Provider>;
}

function SessionPicker(props: Omit<SearchSelectorProps<Run>, "open" | "onOpenChange">) {
  const { open, onOpenChange } = useContext(SessionPickerContext);
  return <SearchSelector {...props} open={open} onOpenChange={onOpenChange} />;
}

function sessionOptions(title: ReactNode, sessions: readonly Run[], openRun: string | undefined, onOpenRun: (id: string) => void) {
  const tops = sessions.filter(isConductor);
  const conductors = new Map(tops.map((r) => [r.id, r]));
  const delivered = sessions.filter((r) => !isConductor(r) && !conductors.has(r.conductorRunId ?? ""));
  const options = [...tops.flatMap((c) => [c, ...sessions.filter((r) => r.conductorRunId === c.id)]), ...delivered];
  return <SessionPicker title={title} label="Select session" placeholder="Find a session…" options={options}
    optionKey={(run) => run.id} listTestId="sessions"
    optionAttributes={(run) => ({ "data-testid": "session", "data-run": run.id, "data-under": isConductor(run) ? undefined : run.conductorRunId ? "conductor" : "delivered" })}
    current={(run) => run.id === openRun} onPick={(run) => onOpenRun(run.id)}
    searchText={(run) => [runLabel(run), againOf(run, sessions) ? "again" : "", run.model, run.harness, runStatusLabel(run), runStatusShown(run), run.stalled?.text].filter(Boolean).join(" ")}
    group={(run) => {
      const conductor = conductors.get(run.conductorRunId ?? "");
      return isConductor(run) ? "Conductor" : conductor ? `Started by ${runLabel(conductor)}` : "Delivered automatically";
    }}
    renderOption={(run) => (
      <SessionItemContent
        avatar={<AgentAvatar role={run.role ?? DEFAULT_RUN_ROLE} size="lg" live={run.status === "running"} />}
        title={runLabel(run) + (againOf(run, sessions) ? " · again" : "")}
        detail={<>{run.model ?? run.harness ?? "agent"} · {run.startedAt ? <Duration since={run.startedAt} until={run.endedAt} live={run.status === "running"} tone="muted" /> : runStatusShown(run) === "starting" ? "starting" : "not started"}</>}
        trailing={<>{run.id === openRun ? <span className="ds-sr-only">Current session</span> : null}
          {run.stalled ? <Badge data-testid="session-stalled" tone="attention" size="sm" icon="warning" title={run.stalled.text}>stalled</Badge> : null}
          <StatusMark status={runStatusShown(run)} label={runStatusLabel(run)} size="sm" iconOnly={run.status === "completed"} />
        </>} />
    )} />;
}

/** A phase run again in its attempt after one before it stopped: "Implement · again". */
function againOf(run: Run, runs: readonly Run[]): boolean {
  return Boolean(run.phase) && run.phase !== "review" && runs.some((r) => r.id !== run.id && r.phase === run.phase &&
    r.createdAt < run.createdAt && (r.status === "aborted" || r.status === "failed"));
}

/** A stopped session whose step a new session took up again in the same attempt (Try again). */
function retriedRun(run: Run | undefined, runs: readonly Run[]): boolean {
  if (!run || (run.status !== "aborted" && run.status !== "failed")) return false;
  return runs.some((r) => r.attempt === run.attempt && r.phase === run.phase && r.createdAt > run.createdAt);
}

/** A task's events after a cursor, oldest first, in pages. */
async function allEvents(client: ApiClient, taskId: string, after: number): Promise<PersistedEvent[]> {
  const out: PersistedEvent[] = [];
  for (let page = 0; page < 20; page++) {
    const { events, nextCursor } = await client.events({ taskId, after, limit: 1000 });
    out.push(...events);
    if (events.length < 1000) break;
    after = nextCursor;
  }
  return out;
}

/**
 * What woke a step, when the record says: a fix for the review's findings,
 * for the test's, for a pull request's feedback (and whose); a review of
 * the simplifier's diff or of a pull request's fix; a re-review of a fix;
 * a simplification or a test of a pull request's fix. Only what can be
 * read from the runs, findings and events; nothing guessed. Exported for
 * its unit test: the step row is its only caller.
 */
export function whyItRan(run: Run, index: number, phases: readonly Run[], findings: readonly Finding[], prEvents: readonly PersistedEvent[],
  created?: Record<string, unknown>): string | undefined {
  const earlier = phases.slice(0, index);
  if (run.phase === "fix") {
    switch (fixFor(run, phases, findings, prEvents, created)) {
      case "pull_request": return prFeedbackReason(prEvents, run.createdAt);
      case "test": return "for the test";
      case "review": return "for the review";
    }
  }
  // A pull request's fix is reviewed, simplified, its simplification
  // reviewed and tested (older ones on a candidate branch). An adopted pull request is
  // recorded as opened before its first test: only a feedback fix before a
  // step makes it one of that fix.
  const ofPullRequestFix = () => earlier.some((r) => r.attempt === run.attempt &&
    (r.reviewOf === "pull_request_fix" || (r.phase === "fix" && fixFor(r, phases, findings, prEvents) === "pull_request")));
  if (run.phase === "review" && run.reviewOf === "simplify" && ofPullRequestFix()) return "of the simplifier's diff on the pull request's fix";
  if (run.phase === "review" && run.reviewOf) return REVIEW_OF[run.reviewOf];
  if ((run.phase === "test" || run.phase === "simplify") && ofPullRequestFix()) return "of the pull request's fix";
  if (run.phase === "review" && earlier.some((r) => r.phase === "fix")) {
    const found = findings.filter((f) => f.runId === run.id).length;
    return found === 0 ? "no findings" : undefined;
  }
  return undefined;
}

/**
 * A finding's status in a word closer than its own, when it has one: a
 * tester's finding a person waived is Waived, as the criteria it blocked
 * are. Its status stays accepted; the orchestrator's resolution note says
 * how it was settled (delivery.WaivedNote).
 */
export function findingStatusLabel(f: Pick<Finding, "status" | "resolutionNote">): string | undefined {
  return f.status === "accepted" && (f.resolutionNote ?? "").startsWith(WAIVED_NOTE) ? "Waived" : undefined;
}

/** delivery.WaivedNote. */
const WAIVED_NOTE = "waived by a person: ";

/** What a review limited to a range checks, as its step says it. */
const REVIEW_OF: Readonly<Record<NonNullable<Run["reviewOf"]>, string>> = {
  simplify: "of the simplifier's diff",
  pull_request_fix: "of the pull request's fix",
  fix_round: "of what changed since the last round",
};

/**
 * Whose findings a fix Run was sent: the tester's (any of them is), the
 * reviewers', or a pull request's feedback. What its run.created says
 * decides first: an adopted pull request is recorded as opened before its
 * first review, so when it opened decides only when the record says neither.
 */
export function fixFor(run: Run, phases: readonly Run[], findings: readonly Finding[], prEvents: readonly PersistedEvent[],
  created?: Record<string, unknown>): "review" | "test" | "pull_request" {
  const tests = new Set(phases.filter((r) => r.phase === "test").map((r) => r.id));
  // A Run read from an older backend lists none; its run.created may.
  const createdIds = Array.isArray(created?.findingIds) ? created.findingIds.filter((id): id is string => typeof id === "string") : [];
  const ids = run.findingIds?.length ? run.findingIds : createdIds;
  if (findings.some((f) => ids.includes(f.id) && f.runId && tests.has(f.runId))) return "test";
  if (ids.length > 0) return "review";
  if (typeof created?.prFeedbackCount === "number" && created.prFeedbackCount > 0) return "pull_request";
  return prEvents.some((e) => e.eventType === "pull_request.opened" && instant(e.occurredAt) < instant(run.createdAt))
    ? "pull_request" : "review";
}

/** Which pull request feedback, at or before `at`, a fix answered. */
export function prFeedbackReason(prEvents: readonly PersistedEvent[], at: string): string {
  // A checks event whose verdict did not change (read access lost or
  // regained) woke no fixer.
  const feedback = prEvents.findLast((e) => instant(e.occurredAt) <= instant(at) &&
    (e.eventType === "pull_request.commented" || e.eventType === "pull_request.reviewed" ||
      (e.eventType === "pull_request.checks_changed" && e.payload.to !== e.payload.from)));
  if (feedback?.eventType === "pull_request.checks_changed") return "for failing CI";
  const author = typeof feedback?.payload.author === "string" ? feedback.payload.author : null;
  return author ? `for ${author}'s review` : "for the pull request's feedback";
}

/** A completed review's findings in a word: those at the fix bar (sent back to be fixed), then the rest. */
export function reviewFindingsNote(findings: readonly Pick<Finding, "severity" | "trivial">[]): string {
  if (findings.length === 0) return "no findings";
  const blocking = findings.filter(atFixBar).length;
  return `${blocking} blocking${findings.length > blocking ? `, ${findings.length - blocking} more` : ""}`;
}

function PhaseStep({ run, findings, plan, why, nothingAdded, onOpen }: {
  run: Run; findings: Finding[]; plan: { done: number; total: number; current: string | null } | undefined; why: string | undefined;
  nothingAdded: boolean; onOpen: () => void;
}) {
  const heads = Object.entries(run.heads);
  const running = run.status === "running";
  const note = run.status === "failed" && run.error
    ? <span title={run.error}>{shortError(run.error, 80)}</span>
    : run.phase === "review" && run.status === "completed"
      ? `${run.reviewOf && why ? `${why} · ` : ""}${reviewFindingsNote(findings)}`
      : why;
  return (
    <StepRow
      data-testid="phase"
      data-phase={run.phase}
      data-status={runStatusShown(run)}
      onOpen={onOpen}
      avatar={<AgentAvatar role={run.role ?? DEFAULT_RUN_ROLE} size="lg" live={running} />}
      label={nothingAdded ? `${runLabel(run)} · nothing to add` : runLabel(run)}
      data-nothing-added={nothingAdded || undefined}
      note={note}
      status={<StatusMark status={runStatusShown(run)} label={runStatusLabel(run)} size="sm" iconOnly={run.status === "completed"} />}
      meta={heads.length === 0 ? undefined : heads.length === 1 ? heads[0]![1].slice(0, 7) : `${heads.length} repos`}
      metaTitle={heads.length > 0 ? heads.map(([repo, sha]) => `${repo} ${sha}`).join("\n") : undefined}
      duration={run.startedAt ? <Duration since={run.startedAt} until={run.endedAt} live={running} tone="muted" /> : "—"}
      below={running && plan ? (
        <>
          <PlanMeter done={plan.done} total={plan.total} width={72} />
          <span className="ds-tnum">{plan.done} of {plan.total}</span>
          {plan.current ? <span className="planNow">{plan.current}</span> : null}
        </>
      ) : undefined}
    ><RunReplacement run={run} /></StepRow>
  );
}

/**
 * A pull request as the pipeline's last step. With several (work across
 * repositories), each names its repository; they share the branch. One the
 * task took over was already open: a state, not a step dude ran.
 */
function PullRequestStep({ pr, named, adopted }: { pr: PullRequest; named: boolean; adopted: boolean }) {
  const label = adopted ? <>Pull request · #{pr.number} already open</>
    : named ? <><span className="ds-mono">{pr.repositoryName}</span> #{pr.number}</> : <>Pull request #{pr.number}</>;
  return (
    <StepRow
      data-testid="pr-step"
      data-phase="pr"
      data-status={pr.state}
      data-adopted={adopted || undefined}
      href={pr.url}
      avatar={<DudeMark size={32} />}
      label={label}
      note={pr.title}
      // The row is the link to GitHub already: its state is a mark, not a second link inside it.
      status={<PrChip pr={pr} as="span" size="sm" showNumber={false} />}
      meta={pr.headBranch}
    />
  );
}

/**
 * Where a finding was fixed, as a way there: the fix the re-review that
 * resolved it judged — the last before that review — as "Fix 2" when
 * there were several, or the review itself when no fix is known.
 */
function resolvedIn(item: TaskDetail, reviewId: string, onOpenRun: (id: string) => void) {
  const review = item.runs.find((r) => r.id === reviewId);
  const fixes = item.runs.filter((r) => r.phase === "fix" && r.attempt === review?.attempt).sort((x, y) => x.createdAt.localeCompare(y.createdAt));
  const index = review ? fixes.findLastIndex((r) => r.createdAt < review.createdAt) : -1;
  const fix = fixes[index];
  const label = fix ? (fixes.length > 1 ? `${runLabel(fix)} ${index + 1}` : runLabel(fix)) : review ? runLabel(review) : "its review";
  return (
    <Button size="sm" variant="quiet" onClick={() => onOpenRun(fix?.id ?? reviewId)} data-testid="finding-fixed-in">
      {label}
    </Button>
  );
}

/**
 * What a person or dude did to the task, newest first, by name: every
 * attempt's, each line marked with its attempt once there are several.
 * A line's way to what it names opens it on that line's attempt.
 */
function Activity({ events, people, runs, prs, source, current, many, shown, taskKey, onOpenRun, onShow }: {
  events: readonly PersistedEvent[]; people: People; runs: readonly Run[]; prs: readonly PullRequest[]; source: TaskSource | null; current: number;
  many: boolean; shown: number; taskKey: string | null; onOpenRun: (runId: string) => void; onShow: (attempt: number, tab: string) => void;
}) {
  // A task never started over keeps the Activity it had: no attempt marks, ways there, or the lines that carry them.
  const lines = useMemo(() => {
    const all = activityLines(events, people, runs, prs, current, taskKey, source);
    return many ? all : all.filter((l) => !l.attemptOnly).map((l): ActivityLine => ({ ...l, open: undefined }));
  }, [events, people, runs, prs, current, many, taskKey, source]);
  const [kinds, setKinds] = useState<string[]>([]);
  const [persons, setPersons] = useState<string[]>([]);
  const [attempts, setAttempts] = useState<string[]>([]);
  const displayed = filterActivity(lines, kinds, persons, attempts);
  const kindOptions = withCounts(Object.entries(ACTIVITY_KINDS).map(([value, label]) => ({ value, label })), lines, (l) => l.kind);
  const personOptions = withCounts([...new Map(lines.map((l) => [l.personId, l.personName]))].map(([value, label]) => ({ value, label })), lines, (l) => l.personId);
  const attemptOptions = withCounts([...new Set(lines.map((l) => l.attempt))].map((n) => ({ value: String(n), label: n === null ? "Task conductor" : `Attempt ${n}${n === current ? " · current" : ""}` })),
    lines, (l) => String(l.attempt));
  const now = Date.now();
  return (
    <PageWithRail rail={<PageRail aria-label="Activity filters">
      <PageRailBlock label="Show"><FacetList label="Event kind" value={kinds} onValueChange={setKinds} options={kindOptions} /></PageRailBlock>
      <PageRailBlock label="People"><FacetList label="Activity person" value={persons} onValueChange={setPersons} options={personOptions} />
        <p className="muted">Newest first. Counts include every timeline item before filters. No selections means all.</p></PageRailBlock>
      {many ? <PageRailBlock label="Attempts"><FacetList label="Activity attempt" value={attempts} onValueChange={setAttempts} options={attemptOptions} /></PageRailBlock> : null}
    </PageRail>}><div className="taskPane">
    {!displayed.length ? <EmptyState compact icon="list" title={lines.length ? "No matching activity" : "Nothing yet"} description="Clear filters to show more of the task timeline." /> : null}
    <Timeline wide data-testid="activity">
      {displayed.map((l) => (
        <TimelineItem key={l.id} who={l.who} quote={l.quote} when={<Duration ms={Math.max(0, now - Date.parse(l.at))} format="age" tone="muted" />}
          data-testid="activity-item" data-attempt={l.attempt ?? undefined}>
          {l.text}
          {many && l.attempt !== null ? <span className="lineAttempt" data-shown={l.attempt === shown || undefined}> · attempt {l.attempt}</span> : null}
          {l.open ? (
            <>
              {" "}
              <Button size="sm" variant="quiet" trailingIcon="arrow-right" data-testid="activity-open"
                onClick={() => (l.open!.runId ? onOpenRun(l.open!.runId) : onShow(l.attempt ?? shown, l.open!.tab))}>
                {l.open.label}
              </Button>
            </>
          ) : null}
        </TimelineItem>
      ))}
    </Timeline>
    </div></PageWithRail>
  );
}

const ACTIVITY_KINDS = { decisions: "Steers & decisions", sessions: "Sessions", prs: "Pull requests", work: "Findings & files", feedback: "Feedback", task: "Task & relations" };

const countOf = (p: Record<string, unknown>) => (Array.isArray(p.itemIds) ? p.itemIds.length : 1);

/**
 * A feedback event in Activity's words: how many items and what became of
 * them, never their words (the ledger holds none). `subject` is whether the
 * words follow who did it (a person or an agent); dude's own acts stand
 * alone. Null for an event not worth a line.
 */
export function feedbackLine(e: PersistedEvent, doer: (runId: string | null) => string): { subject: boolean; text: ReactNode } | null {
  const p = e.payload;
  const n = countOf(p);
  const items = plural(n, "feedback item");
  const routed = typeof p.routedTo === "string" && ROUTED_WORDS[p.routedTo] ? <span className="muted"> · {ROUTED_WORDS[p.routedTo]}</span> : null;
  switch (e.eventType) {
    case EventTypes.FeedbackSubmitted:
      return { subject: true, text: <>submitted {items}{routed}</> };
    case EventTypes.FeedbackDelivered:
      return { subject: false, text: <>{items} {n === 1 ? "was" : "were"} given to the <b>{doer(e.runId)}</b></> };
    case EventTypes.FeedbackReplied:
      return { subject: true, text: <>answered {items}<span className="muted"> · it no longer holds the merge</span></> };
    case EventTypes.FeedbackResolved:
      if (p.verified === true) return { subject: false, text: <>The commit that resolved {items} was published<span className="muted"> · it no longer holds the merge</span></> };
      if (p.accepted === true) return { subject: false, text: <>{items} accepted at the escalation</> };
      return { subject: true, text: <>resolved {items}{typeof p.commit === "string"
        ? <> in <code>{p.commit.slice(0, 7)}</code><span className="muted"> · counts once that commit is published</span></> : null}</> };
    case EventTypes.FeedbackReopened:
      if (p.why === "pull_request_ended") return { subject: false, text: <>{items} opened again<span className="muted"> · its pull request ended while the fix was checked; a fixer checks it again on the follow-up pull request</span></> };
      if (typeof p.why === "string") return { subject: false, text: <>{items} opened again<span className="muted"> · the commit that resolved it was not published</span></> };
      return { subject: true, text: <>reopened {items}{routed}</> };
    default:
      return null;
  }
}
export function filterActivity(lines: readonly ActivityLine[], kinds: readonly string[], persons: readonly string[], attempts: readonly string[]) {
  return lines.filter((l) => inFacet(kinds, l.kind) && inFacet(persons, l.personId) && inFacet(attempts, String(l.attempt)));
}

interface ActivityLine {
  kind: string;
  personId: string;
  personName: string;
  id: string;
  at: string;
  attempt: number | null;
  who: ReactNode;
  text: ReactNode;
  quote?: ReactNode;
  /** A way to what it names: a session, or a tab of its attempt. */
  open?: { label: string; runId?: string; tab: string } | undefined;
  /** Only worth a line once there are attempts to tell apart: findings raised, a file saved. */
  attemptOnly?: boolean;
}

/** The ledger as sentences: the acts worth a line, each with who did it and its attempt. */
export function activityLines(events: readonly PersistedEvent[], people: People, runs: readonly Run[], prs: readonly PullRequest[], current: number, key?: string | null, source?: TaskSource | null): ActivityLine[] {
  const out: ActivityLine[] = [];
  const attemptOf = eventAttempts(runs, prs, current, source);
  // A task with pull requests in several repositories names each by its repository.
  const named = new Set(events.filter((e) => e.eventType === "pull_request.opened").map((e) => e.payload.repo)).size > 1;
  const labels = new Map(runs.map((r) => [r.id, runDoer(r)]));
  // One task's events: dude goes by the same name throughout.
  const taskId = events.find((e) => e.taskId)?.taskId;
  const dude = dudeName(taskId ?? "");
  // Who a Run is ("implementer", "correctness reviewer"), not its stage.
  const doer = (runId: string | null) => (runId && labels.get(runId)) || "agent";
  const session = (runId: string | null) => (runId && labels.has(runId) ? { label: "Open session", runId, tab: "sessions" } : undefined);
  // The Runs each Stop aborted, and the attempt each Stop and start over began.
  const stops = events.filter((e) => e.eventType === "task.stopped");
  const stopNamed = (e: PersistedEvent) => stops.some((s) => Array.isArray(s.payload.runIds) && s.payload.runIds.includes(e.runId));
  const restartOf = (stop: PersistedEvent) => {
    const r = events.find((e) => e.eventType === "task.recovered" && e.payload.via === "stop" && e.cursor > stop.cursor);
    return typeof r?.payload.attempt === "number" ? r.payload.attempt : null;
  };
  // Written between a Stop and start over's stop and its start: that stop's line says it.
  const withinStopRestart = (e: PersistedEvent) => {
    const stop = stops.findLast((s) => s.cursor < e.cursor);
    if (stop?.payload.andRestart !== true) return false;
    const started = events.find((r) => r.eventType === "task.recovered" && r.payload.via === "stop" && r.cursor > stop.cursor);
    return started !== undefined && started.cursor > e.cursor;
  };
  for (const e of events) {
    const by = humanActor(e);
    const name = actorName(by, people.names);
    const face = by ? <PersonAvatar person={{ ...(people.byId.get(by.id) ?? {}), id: by.id, name: name ?? "Someone" }} size={32} /> : null;
    const person = <b>{name ?? "Someone"}</b>;
    const p = e.payload;
    // Its attempt is set below, once the event has made a line.
    const kind = e.eventType.startsWith("pull_request.") ? "prs"
      : e.eventType === "artifact.created" || e.eventType === "review.completed" ? "work"
      : ["run.steered", "question.answered", "task.decided", "task.recovered"].includes(e.eventType) ? "decisions"
      : e.eventType.startsWith("run.") || e.eventType === "question.asked" ? "sessions" : "task";
    const base = { id: e.eventId, at: e.occurredAt, attempt: 0, kind,
      personId: by?.id ?? (e.actor.type === "agent" ? "agents" : "system"),
      personName: name ?? (e.actor.type === "agent" ? "Agents" : "System & integrations") };
    const lines = out.length;
    switch (e.eventType) {
      case "task.created":
        out.push({ ...base, who: face, text: <>{person} created the task</> });
        break;
      case "workflow.transitioned":
        break;
      case EventTypes.RunChecksJudged: {
        const { outcome, quote } = checksJudgedLine(p);
        out.push({ ...base, who: <DudeMark size={32} />, text: <>The <b>{doer(e.runId)}</b>'s checks {outcome}</>, quote, open: session(e.runId) });
        break;
      }
      case EventTypes.TestSkipped: {
        const paths = Array.isArray(p.paths) ? p.paths.map(String) : [];
        const n = Array.isArray(p.criteria) ? p.criteria.length : 0;
        const ofRound = <>of {doer(typeof p.fromRunId === "string" ? p.fromRunId : null)}</>;
        const why = p.why === "merged target branch touched none of the task's files"
          ? <>the merge of the target branch before the pull request touches none of the task's files; the pull request's CI checks it. {n === 1 ? <>The verdict {ofRound} stands.</> : <>The {plural(n, "verdict")} {ofRound} stand.</>}</>
          : <>the change since the last test touches only paths no criterion depends on. Its {plural(n, "verdict")} stand.</>;
        out.push({ ...base, kind: "work", who: <DudeMark size={32} />,
          text: <><b>{dude}</b> did not run the tester again: {why}</>,
          quote: paths.join("\n") || undefined, open: typeof p.fromRunId === "string" ? session(p.fromRunId) : undefined });
        break;
      }
      case "run.steered":
        out.push({ ...base, who: p.by === "conductor" ? <AgentAvatar role="conductor" size="lg" /> : face,
          text: <>{p.by === "conductor" ? <b>The conductor</b> : person} steered the {doer(e.runId)}</>, quote: String(p.text ?? "") });
        break;
      case "question.answered": {
        // A writer's question its conductor answered (ask_conductor) is the conductor's answer, as its steer is.
        const byConductor = p.by === "conductor";
        out.push({ ...base, who: byConductor ? <AgentAvatar role="conductor" size="lg" /> : face,
          text: <>{byConductor ? <b>The conductor</b> : person} answered the {doer(e.runId)}</>, quote: String(p.answer ?? "") });
        break;
      }
      case EventTypes.RunTurnRetried:
        out.push({ ...base, who: <DudeMark size={32} />, text: <>The <b>{doer(e.runId)}</b>'s turn failed: {turnRetriedNotice(p)}</>,
          open: session(e.runId) });
        break;
      case "run.paused":
        if (by) out.push({ ...base, who: face, text: <>{person} paused the {doer(e.runId)}</> });
        break;
      case "run.resumed":
        if (by) out.push({ ...base, who: face, text: <>{person} resumed the {doer(e.runId)}</> });
        break;
      case "run.aborted":
        // A Stop's abort of each Run is said once, by the task.stopped line that names them.
        if (p.by === "stop" && stopNamed(e)) break;
        out.push({ ...base, who: face ?? <DudeMark size={32} />, text: <>{by ? person : <b>{dude}</b>} aborted the {doer(e.runId)}</>,
          quote: p.reason ? String(p.reason) : undefined, open: session(e.runId) });
        break;
      case "task.stopped": {
        const runIds = Array.isArray(p.runIds) ? p.runIds.filter((id): id is string => typeof id === "string") : [];
        const stoppedWhat = runIds.length ? <span className="muted"> · stopped {stoppedList(runIds.map((id) => doer(id)))}</span> : null;
        const next = p.andRestart === true ? restartOf(e) : null;
        // The attempt it stopped is its Runs'; Stop and start over's next attempt began in the same write.
        const attempt = (runIds.length ? attemptOf({ ...e, runId: runIds[0]! }) : null) ?? (next !== null ? next - 1 : attemptOf(e) ?? current);
        const decides = p.nextDecider === "conductor" ? "the conductor decides" : p.nextDecider === "policy" ? "Deliver decides" : null;
        out.push({ ...base, kind: "decisions", who: face, quote: p.note ? String(p.note) : undefined,
          text: p.andRestart === true
            ? <>{person} stopped attempt {attempt} and started attempt {next ?? attempt + 1}{decides ? <span className="muted"> · {decides}</span> : null}{stoppedWhat}</>
            : <>{person} stopped the task{stoppedWhat}</> });
        out[lines]!.attempt = attempt;
        continue;
      }
      case "task.recovered":
        // Stop and start over: the stop's line says it.
        if (p.via === "stop") break;
        out.push({ ...base, who: face, quote: p.note ? String(p.note) : undefined,
          text: <>{person} picked the task back up: {p.action === "resume" ? "resumed where it stopped"
            : p.action === "retry" ? "tried again with a new agent" : <>started over as attempt {String(p.attempt ?? "")}</>}</> });
        break;
      case "task.owner_changed": {
        const to = typeof p.to === "string" ? people.names.get(p.to) : undefined;
        out.push({ ...base, who: face, text: <>{person} handed the task to <b>{to ?? "someone else"}</b></> });
        break;
      }
      case "task.decider_changed":
        // Talk it through's own start line says it; the change is not said twice. Nor Stop and start over's.
        if (p.why === "talk it through" || withinStopRestart(e)) break;
        // Deliver's start: no one decided before it, so it says the task was delivered and who decides now.
        if (p.from == null && (p.why === "deliver" || p.why === POLICY_WHY.no_model)) {
          const noModel = p.why === POLICY_WHY.no_model;
          out.push({ ...base, kind: "decisions", who: face ?? <DudeMark size={32} />,
            text: <>{by ? person : <b>{dude}</b>} delivered the task; {noModel ? <>Deliver decides: {POLICY_WHY.no_model}</> : "its conductor decides quietly"}</>,
            quote: p.to === "policy" ? "Deliver" : `Conductor${p.voice === "quiet" ? ", quiet" : ""}` });
          break;
        }
        const side = (d: unknown) => (d === "conductor" ? "Conductor" : "Deliver");
        out.push({ ...base, kind: "decisions", who: face ?? <DudeMark size={32} />,
          text: <>{by ? person : <b>{dude}</b>} {p.to === "policy" ? "let Deliver finish it"
            : p.voice === "quiet" ? "let it finish quietly"
            : p.why === "a person wrote in Chat" ? (p.from === "conductor" ? "wrote in Chat, which has the conductor talk it through" : "wrote in Chat, which gave the decisions to the conductor")
            : p.from === "conductor" ? "had the conductor talk it through"
            : "gave the decisions to the conductor"}</>,
          quote: p.from === "conductor" && p.to === "conductor" ? `Conductor → Conductor, ${p.voice === "quiet" ? "quiet" : "chatty"}`
            : `${p.from == null ? "" : `${side(p.from)} → `}${side(p.to)}${p.voice === "quiet" ? ", quiet" : ""}` });
        break;
      case "task.decided":
        out.push({ ...base, who: face ?? <DudeMark size={32} />, text: <>{p.by === "conductor" ? <b>The conductor</b> : by ? person : <b>{dude}</b>} decided how delivery goes on: {String(p.action ?? "")}</>, quote: p.note ? String(p.note) : undefined });
        break;
      case EventTypes.MachineReset: {
        // A person's Reset of a raised machine: on the task, with the Run it moved when one was live.
        const m = moveWords(p as unknown as MachineResetPayload);
        out.push({ ...base, who: face, text: <>{person} moved the {roleLabel(m.role).toLowerCase()} back to <b>{m.to}</b></>,
          quote: p.note ? String(p.note) : undefined, open: session(e.runId) });
        break;
      }
      case EventTypes.TaskRelationAdded:
      case EventTypes.TaskRelationRemoved: {
        const line = relationLine(e, key, runs);
        if (line) out.push({ ...base, who: by ? face : line.who, text: <>{by ? person : <b>{line.agent}</b>} {line.text}</>, quote: line.why });
        break;
      }
      case EventTypes.TaskAutoStartSet:
        out.push({ ...base, who: face, text: <>{person} set it to start when unblocked — {HOW[String(p.how)] ?? String(p.how ?? "")}</> });
        break;
      case EventTypes.TaskAutoStartCancelled:
        out.push({ ...base, who: face ?? <DudeMark size={32} />, text: p.why === "failed"
          ? <>Start when unblocked could not start it{typeof p.error === "string" ? `: ${p.error}` : ""}. It is no longer set: start it from here.</>
          : <>{by ? person : <b>{dude}</b>} {AUTO_END[String(p.why)] ?? "cancelled start when unblocked"}</> });
        break;
      case EventTypes.TaskAutoStarted: {
        const setBy = typeof p.setByName === "string" ? p.setByName : "its owner";
        const setter = typeof p.setBy === "string" ? people.byId.get(p.setBy) : undefined;
        out.push({ ...base, who: <PersonAvatar person={{ ...(setter ?? {}), id: typeof p.setBy === "string" ? p.setBy : "owner", name: setBy }} size={32} />,
          text: <><b>{String(p.by ?? "")}</b> merged{typeof p.pr === "number" ? ` (#${p.pr})` : ""} — it started ({HOW[String(p.how)] ?? String(p.how ?? "")}), as <b>{firstName(setBy)}</b> asked. Every blocker was checked again: none open.</> });
        break;
      }
      case EventTypes.TaskAutoStartRefused:
        out.push({ ...base, who: <DudeMark size={32} />, text: typeof p.error === "string"
          ? <>Start when unblocked could not start it: {p.error}</>
          : <><b>{String(p.by ?? "")}</b> merged, but it is still blocked by {blockerKeys(p.blockers)}: it starts when they merge</> });
        break;
      case EventTypes.TaskUnblocked:
        out.push({ ...base, who: <DudeMark size={32} />, text: <><b>{String(p.by ?? "")}</b> merged{typeof p.pr === "number" ? ` (#${p.pr})` : ""} — it can start</> });
        break;
      case EventTypes.TaskBlockerUnmerged: {
        const marker = typeof p.person === "string" ? people.names.get(p.person) : undefined;
        out.push({ ...base, who: <DudeMark size={32} />, text: <><b>{String(p.by ?? "")}</b> was marked done{marker ? <> by <b>{marker}</b></> : null} with nothing merged. It still blocks this: only merged work releases what waits on it.</> });
        break;
      }
      case EventTypes.TaskStartOverridden:
        out.push({ ...base, who: face, quote: p.note ? String(p.note) : undefined,
          text: <>{person} started it anyway, past {blockerKeys(p.blockers, true)} — {HOW[String(p.how)] ?? String(p.how ?? "")}</> });
        break;
      case EventTypes.TaskClosed:
      case EventTypes.TaskReopened:
      case EventTypes.TaskArchived:
      case EventTypes.TaskUnarchived: {
        const text = lifecycleLine(e, key, events);
        if (text) out.push({ ...base, who: face ?? <DudeMark size={32} />, text: <>{by ? person : <b>{dude}</b>} {text}</>,
          quote: e.eventType === EventTypes.TaskClosed && p.note ? String(p.note) : undefined });
        break;
      }
      case "question.asked":
        if (p.kind === "agent") out.push({ ...base, who: <AgentAvatar role="implementer" size="lg" />, text: <>The <b>{doer(e.runId)}</b> asked a question</>, quote: String(p.prompt ?? ""), open: session(e.runId) });
        break;
      case "run.created": {
        if (typeof p.phase !== "string") break;
        let role: Run["role"] & string = DEFAULT_RUN_ROLE;
        if (typeof p.role === "string") {
          role = p.role as Run["role"] & string;
        } else if (p.phase === "review") {
          role = "reviewer";
        }
        // A review round's own event names no Run, only its reviewers, each of whose Runs has a line of its own: the round is a stage.
        const reviewers = !e.runId && Array.isArray(p.reviewers) ? p.reviewers.map(String) : null;
        const text = reviewers ? <>A <b>review round</b> started: {reviewers.map(reviewerCategoryInSentence).join(", ")}</>
          : <>The <b>{(e.runId && labels.get(e.runId)) || runDoer({ phase: p.phase, category: typeof p.category === "string" ? p.category : null })}</b> started</>;
        out.push({ ...base, who: <AgentAvatar role={role} size="lg" />, text, open: session(e.runId) });
        break;
      }
      case "review.completed": {
        const count = Number(p.count ?? 0);
        if (count > 0) out.push({ ...base, who: <AgentAvatar role="reviewer" size="lg" />, text: <>The <b>{doer(e.runId)}</b> raised {plural(count, "finding")}</>, open: { label: "Show findings", tab: "findings" }, attemptOnly: true });
        break;
      }
      case "artifact.created":
        out.push({ ...base, who: <AgentAvatar role={(runs.find((r) => r.id === e.runId)?.role ?? DEFAULT_RUN_ROLE)} size="lg" />,
          text: <>The <b>{doer(e.runId)}</b> saved <span className="ds-mono">{String(p.name ?? "a file")}</span></>, open: { label: "Show file", tab: "files" }, attemptOnly: true });
        break;
      case EventTypes.FeedbackSubmitted:
      case EventTypes.FeedbackDelivered:
      case EventTypes.FeedbackReplied:
      case EventTypes.FeedbackResolved:
      case EventTypes.FeedbackReopened: {
        const line = feedbackLine(e, doer);
        if (!line) break;
        // Who did it leads the words when they name a doer; dude's own acts stand alone.
        let who: ReactNode = <DudeMark size={32} />;
        let text = line.text;
        if (line.subject && by) {
          who = face;
          text = <>{person} {line.text}</>;
        } else if (line.subject && e.actor.type === "agent") {
          const run = e.runId ? runs.find((r) => r.id === e.runId) : undefined;
          who = <AgentAvatar role={run?.role ?? DEFAULT_RUN_ROLE} size="lg" />;
          text = <>The <b>{doer(e.runId)}</b> {line.text}</>;
        } else if (line.subject) {
          text = <><b>{dude}</b> {line.text}</>;
        }
        out.push({ ...base, kind: "feedback", who, text, open: { label: "Show", tab: "feedback" } });
        break;
      }
      default: {
        // What happened to a pull request: by the GitHub login that did it,
        // or the person who did it from here, or dude, or GitHub.
        const line = pullRequestActivity(e, named);
        if (!line) break;
        const who = line.actorId ? face : line.who
          ? <PersonAvatar person={{ id: `gh:${line.who}`, name: line.who }} size={32} />
          : line.byDude ? <DudeMark size={32} /> : <AgentAvatar role="integration" size="lg" />;
        const said = line.parts ? <MonoWords words={line.parts} /> : line.text;
        const text = line.actorId ? <>{person} {said}</> : line.byDude ? <><b>{dude}</b> {said}</> : said;
        out.push({ ...base, who, text, quote: line.quote ? <GitHubBody source={line.quote} /> : undefined, ...(e.eventType === "pull_request.opened" ? { open: { label: "Show", tab: "overview" } } : {}) });
        break;
      }
    }
    if (out.length > lines) out[lines]!.attempt = attemptOf(e);
  }
  return out.reverse();
}

const HOW: Record<string, string> = { deliver: "Deliver", talk: "Talk it through" };

/** The Runs a Stop aborted, by who they are: "the conductor and 2 correctness reviewers". */
function stoppedList(doers: readonly string[]): string {
  const counts = new Map<string, number>();
  for (const d of doers) counts.set(d, (counts.get(d) ?? 0) + 1);
  return keyList([...counts].map(([d, n]) => (n === 1 ? `the ${d}` : `${n} ${d}s`)));
}

/**
 * A lifecycle event in Activity's words, after who did it
 * (docs/design/tracking-work.md, "Data, API, events"): "closed CP-63 as a
 * duplicate of CP-62 — CP-47, which waited on CP-63, now waits on CP-62".
 * A close with andArchived and the task.archived {viaClose} it caused are
 * one line, the close's; the archive alone says nothing. Null for no line.
 */
export function lifecycleLine(e: PersistedEvent, key: string | null | undefined, events: readonly PersistedEvent[]): ReactNode {
  const p = e.payload;
  const here = <b>{key ?? "the task"}</b>;
  const resolution = typeof p.resolution === "string" ? (p.resolution as TaskResolution) : null;
  switch (e.eventType) {
    case EventTypes.TaskClosed: {
      const archived = p.andArchived === true ? " and archived it" : "";
      if (resolution === "duplicate" && typeof p.duplicateOf === "string") {
        const handed = Array.isArray(p.handedOver) ? p.handedOver.filter((k): k is string => typeof k === "string") : [];
        return <>closed {here} as a duplicate of <b>{p.duplicateOf}</b>{archived}{handed.length
          ? <> — <b>{keyList(handed)}</b>, which waited on {key ?? "it"}, now {handed.length === 1 ? "waits" : "wait"} on {p.duplicateOf}</> : null}</>;
      }
      const removed = Array.isArray(p.removedRelations) ? p.removedRelations.filter((k): k is string => typeof k === "string") : [];
      return <>closed {here} as {resolution ? RESOLUTION_LABEL[resolution] : "closed"}{archived}{removed.length
        ? <><span className="muted"> · {keyList(removed)} no longer {removed.length === 1 ? "waits" : "wait"} on it</span></> : null}</>;
    }
    case EventTypes.TaskReopened:
      return <>reopened {here}{typeof p.was === "string" && p.was in RESOLUTION_LABEL ? <> (was {RESOLUTION_LABEL[p.was as TaskResolution]})</> : null}</>;
    case EventTypes.TaskArchived: {
      // Said by the close it came with.
      if (p.viaClose === true && events.some((c) => c.eventType === EventTypes.TaskClosed && c.eventId === e.causationId)) return null;
      return <>archived {here}{typeof p.viaEpic === "string" ? " with its epic" : ""}</>;
    }
    case EventTypes.TaskUnarchived:
      return <>unarchived {here}</>;
  }
  return null;
}

/** How a start when unblocked ended without firing, after who ended it. */
const AUTO_END: Record<string, string> = {
  owner: "cancelled start when unblocked",
  started: "started it, which ends start when unblocked",
  owner_changed: "handed it to someone else, which ends start when unblocked: it was the old owner's to set",
  unblocked_by_removal: "removed its last open blocker, which ends start when unblocked: it can start now",
  closed: "closed it, which ends start when unblocked",
  archived: "archived it, which ends start when unblocked",
};

type ChecksVerdict = { command?: string; result?: string; reason?: string; decision?: string; callId?: string;
  decisionCursor?: number; by?: string;
  waiver?: { role?: string; note?: string }; waiverReason?: string; judgeReason?: string };

/**
 * How a check's recorded result reads: one passed without a backed pass says so, never "pass", and names who
 * passed it: the conductor (`by`), or the judge on turns judged before the conductor decided checks.
 */
function checkResultLabel(v: ChecksVerdict): string | undefined {
  const who = v.by === "conductor" ? "the conductor" : "the judge";
  if (v.result === "pre-existing") return `pre-existing, passed by ${who}: it fails the same at the commit of the target branch the task builds on`;
  if (v.result === "deferred") return `deferred, passed by ${who}: a later phase runs it`;
  return undefined;
}

/**
 * A run.checks.judged event's outcome ("were verified") and its quote: the send-back message, then each verdict.
 * `unchanged` is a turn that changed nothing it could push: no report was judged, and it is not a pass of any check.
 * `judgePassed` (its JSON name kept) is a verified turn some of whose reported failures or unrun checks the conductor
 * passed, or the judge on older turns; each verdict's `by` says which.
 */
function checksJudgedLine(p: Record<string, unknown>): { outcome: string; quote: string } {
  const verdicts = Array.isArray(p.checks) ? p.checks as ChecksVerdict[] : [];
  const byConductor = verdicts.some((v) => v.by === "conductor");
  let outcome: string;
  if (p.skipped) outcome = "were not verified by a conductor";
  else if (p.waived) outcome = "were waived";
  else if (p.unchanged) outcome = "were not needed: it changed nothing";
  else if (p.carried && p.verified) outcome = "carried a person's waiver";
  else if (p.judgePassed && p.verified) outcome = `were verified, with failures ${byConductor ? "the conductor" : "the judge"} passed`;
  else if (p.verified) outcome = "were verified";
  else outcome = "were not verified";
  const details = verdicts.map((v) => `${v.command ?? "Check"}: ${checkResultLabel(v) ?? v.result ?? v.decision ?? "unverified"}${v.reason ? ` — ${v.reason}` : ""}${v.waiverReason ? ` — ${v.waiverReason}` : ""}${v.judgeReason ? ` — ${v.judgeReason}` : ""}${v.callId ? ` (judgement ${v.callId})` : ""}${v.by === "conductor" ? ` (decided by the conductor${v.decisionCursor ? `, event ${v.decisionCursor}` : ""})` : ""}`
    + (v.waiver ? `\nWaived by a person for the ${v.waiver.role ?? "earlier Run"}: ${v.waiver.note ?? ""}` : "")).join("\n");
  return { outcome, quote: [typeof p.message === "string" ? p.message : "", details].filter(Boolean).join("\n") };
}

/** "CP-41 and CP-43", or with their states: "CP-38 (failed)". */
function blockerKeys(raw: unknown, states = false): string {
  const list = Array.isArray(raw) ? raw.filter((b): b is { key: string; status: TaskStatus } => typeof b?.key === "string") : [];
  if (list.length === 0) return "its blockers";
  return states ? blockerList(list) : keyList(list.map((b) => b.key));
}

/**
 * A relation added or removed, said from this task's side: "added blocked
 * by CP-40", "removed related WEB-9". An agent's names it as its owner's
 * agent, on the owner's face with the agent's tile.
 */
function relationLine(e: PersistedEvent, here: string | null | undefined, runs: readonly Run[]): { text: ReactNode; why?: string | undefined; who: ReactNode; agent: string } | null {
  const p = e.payload as { kind?: string; from?: string; to?: string; why?: string };
  if (!p.from || !p.to) return null;
  const mine = here ?? p.to;
  const other = p.from === mine ? p.to : p.from;
  const side = p.kind === "related" ? "related" : p.kind === "supersedes" ? (p.to === mine ? "superseded by" : "supersedes")
    : p.to === mine ? "blocked by" : "blocks";
  const verb = e.eventType === EventTypes.TaskRelationAdded ? "added" : "removed";
  const run = e.runId ? runs.find((r) => r.id === e.runId) : undefined;
  const role = run?.role ?? "conductor";
  return { text: <>{verb} {side} <b>{other}</b></>, why: p.why, who: <AgentAvatar role={role} size="lg" />,
    agent: run ? `The ${runLabel(run).toLowerCase()}` : "An agent" };
}
