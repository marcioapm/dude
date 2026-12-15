/**
 * The API without a backend: the mockups' world, answered from memory.
 * For seeing the screens and the gallery's scenarios in the real app —
 * `?fixtures=a` … `e` (or `dude.fixtures` in localStorage), outside
 * production builds, which never load this module. Reads come from
 * `data.ts`; writes to servers change what the next read returns, so
 * Start, Stop and Preview branch move things as a backend would, if a
 * little faster. `dude.fixtures.run` in localStorage turns the task's run
 * paused, or into a branch preview (no agent), or stopped — aborted, failed
 * or started over — for the screens' other states.
 */

import type { ServerScenario } from "@dude/design-system/fixtures/servers";
import { PREVIEW_DOMAIN, RUN_SUFFIX, previewEgress, previewRun, server, serverRecipes } from "@dude/design-system/fixtures/servers";
import type { NavProject } from "@dude/design-system";
import { canStart, canStop, feedbackHolds } from "@dude/design-system";
import type { AddServer, AgentEgressMode, OverlayAnchor, PersistedEvent, PreviewFeedbackItem, ProjectSecret, PreviewSettings, Recipe, RecipeInput, RefusedName, RunServer, SecretRecipient, SessionDetail, SessionsList, SettingsPatch, SettingsResponse, TaskServers } from "@dude/domain";
import { ATTACHMENT_LIMITS, ATTACHMENT_TYPES, DEFAULT_SECRET_RECIPIENTS, EPIC_NOTES_MAX, egressAllows, egressProblem, SECRET_RECIPIENTS_REQUIRED, secretHint, secretNameProblem } from "@dude/domain";
import { EventTypes, TERMINAL_RUN_STATUSES, UNARCHIVE_FIRST, closedBy, lifecycleEnded } from "@dude/domain";
import type { CloseDecision } from "@dude/design-system/components";
import type { EpicNote, EpicNotes, EpicPeers, EpicThreads, FeedbackDraftInput, FeedbackItem, FeedbackList, NoteRecord, PinNoteInput, PinnedNote } from "@dude/domain";
import { RUN_KEY, SERVERS_KEY } from "./scenario.ts";
import { KAI_SUBMIT, TASK_WEB, previewFeedbackFor, runningRuns, taskServerFeedback } from "./projectServers.ts";
import { branchComments, branchDiffFor, branchState, snapshots } from "./branchDiff.ts";
import { FixtureAutomations } from "./automations.ts";
import { automationActivity, automationLater } from "./automationActivity.ts";
import { FixtureOrgSecrets } from "./orgSecrets.ts";
import { CONDUCTOR_RUN, PEER_NOTES, PEER_STATES, PEER_THREADS, conductorEvents, implementerPeerEvents } from "./peers.ts";
import type { OpenSessionsList } from "@dude/domain";
import type { ChatProvider, ChatRequestRow } from "@dude/domain";
import { ORG_SESSIONS, openSessionsList, orgSessionEvents, orgSessionsList } from "./orgSessions.ts";
import { PROPOSALS_SESSION, proposalsCase, proposalsEvents, proposalsList, proposalsSession } from "./proposals.ts";
import type { ServerLogLine } from "@dude/design-system";
import { ApiClient, ApiError, READY_FOR_REVIEW_WAITING, type Artifact, type AttachmentLimits, type DeliveryFilter, type MeAnswer, type Member, type ProjectDetail, type RecoverAction, type RecoveryOptions, type ReviewerCandidate, type ReviewQuestion, type Run, type RunDetail, type StopRequest, type StopResult, type TaskDetail, type TaskMetrics, type TaskRelations, type Verification } from "../api/client.ts";
import { EPIC, FINDINGS, REVIEW_QUESTIONS, MACHINE_SIZES, METRICS, MODEL_TIERS, ORG, PEOPLE, PROJECT, PULL_REQUEST, RESTART, RESTARTED_ARTIFACTS, RESTARTED_FINDINGS, RESTARTED_PULL_REQUESTS, RESTARTED_RUNS, REVIEWERS, RUN_ID, RUN_IMPLEMENT, REFUSED, SETTINGS, STALLED_TEXT, TASK_ID, YOU, OVERVIEW_VIEWS, conductorMove, eventsFor, logsFor, overviewEvents, overviewMetrics, overviewPullRequests, overviewRuns, navigationFor, raisedMove, refusedMove, restartedMetrics, runDetailFor, serversFor, sessionMove, startOverRaise, taskFor, withViewerAsks, type OverviewView, type RefusedMachineView } from "./data.ts";

type LedgerQuery = { runId?: string | undefined; taskId?: string | undefined; sessionId?: string | undefined; automationRunId?: string | undefined; after?: number | undefined };
export type { LedgerQuery };

/** Slack, as the fixtures' backend lists it. */
const SLACK: ChatProvider = { id: "slack", name: "Slack", glyph: "slack", workspaceWord: "workspace" };
const CHAT_BUILT_IN = "You route a message someone wrote to dude, a software-delivery system, from a team chat.\n(The rest of dude's built-in instructions.)";

/**
 * An EventSource over the fixtures: on open it replays the scope's ledger
 * (the backfill the real stream sends), then stays quiet until the fixture
 * client changes something, when it sends the `servers.changed` a backend
 * would — so the screens re-read through the same path they do for real.
 */
const streams = new Set<QuietEventSource>();
// The same scope fields, in the same order, as the control plane's live `EventFilter` (events/bus.ts).
const SCOPES = ["sessionId", "projectId", "runId", "taskId", "automationRunId"] as const;
let streamCursor = 1_000_000;
let ledger: ((params: LedgerQuery) => PersistedEvent[]) | null = null;
class QuietEventSource extends EventTarget {
  static readonly CONNECTING = 0;
  static readonly OPEN = 1;
  static readonly CLOSED = 2;
  readyState = 0;
  onopen: ((e: Event) => void) | null = null;
  onmessage: ((e: MessageEvent) => void) | null = null;
  onerror: ((e: Event) => void) | null = null;
  #opening: ReturnType<typeof setTimeout>;
  constructor(readonly url: string) {
    super();
    streams.add(this);
    const q = new URL(url, window.location.origin).searchParams;
    // Opens a moment later, as a socket would; closed before then, it never
    // opens (StrictMode mounts, unmounts and mounts again).
    this.#opening = setTimeout(() => {
      if (this.readyState !== 0) return;
      this.readyState = 1;
      this.onopen?.(new Event("open"));
      if (q.get("live") || !ledger) return;
      const params = { ...(q.get("runId") ? { runId: q.get("runId")! } : {}), ...(q.get("taskId") ? { taskId: q.get("taskId")! } : {}),
        ...(q.get("sessionId") ? { sessionId: q.get("sessionId")! } : {}),
        ...(q.get("automationRunId") ? { automationRunId: q.get("automationRunId")! } : {}), after: Number(q.get("after") ?? 0) };
      for (const e of ledger(params)) this.onmessage?.(new MessageEvent("message", { data: JSON.stringify(e) }));
      // An automation run's turns that arrive after it opens, as its live stream sends them.
      const later = params.automationRunId ? automationLater(params.automationRunId) : [];
      if (later.length) {
        this.#later = setTimeout(() => {
          if (this.readyState !== 1) return;
          for (const e of later) this.onmessage?.(new MessageEvent("message", { data: JSON.stringify(e) }));
        }, 1500);
      }
    }, 20);
  }
  #later: ReturnType<typeof setTimeout> | undefined;
  /** Whether the backend's stream for this URL's scope would send `event` (the control plane's `matches`, events/bus.ts). */
  accepts(event: PersistedEvent): boolean {
    const q = new URL(this.url, window.location.origin).searchParams;
    return SCOPES.every((k) => !q.get(k) || q.get(k) === event[k]);
  }
  close() {
    clearTimeout(this.#opening);
    clearTimeout(this.#later);
    this.readyState = 2;
    streams.delete(this);
  }
}

/** Send an event down every open fixture stream whose scope takes it, as the backend would. */
export function emit(event: Omit<PersistedEvent, "cursor" | "eventId">): void {
  const cursor = ++streamCursor;
  const data = { ...event, cursor, eventId: `evt_fx_${cursor}` } as PersistedEvent;
  for (const s of streams) if (s.readyState === 1 && s.accepts(data)) s.onmessage?.(new MessageEvent("message", { data: JSON.stringify(data) }));
}

/** Install the quiet stream for the fixtures; call once, before the app mounts. */
export function installFixtureStream(): void {
  (window as unknown as { EventSource: unknown }).EventSource = QuietEventSource;
}

/**
 * A page of preview feedback as the list route returns it: ordered by id,
 * which the API's ids follow in time (newId), so the fixtures order by
 * createdAt; ascending with `after`, or newest first (`order: "desc"`) with
 * `before`; the cursor is the page's last id.
 */
export function pagePreviewFeedback(items: ReadonlyArray<PreviewFeedbackItem>,
    params: { status?: "open" | "resolved" | "all"; after?: string; before?: string; order?: "asc" | "desc"; limit?: number }) {
  const status = params.status ?? "open";
  const asc = [...items].filter((i) => status === "all" || i.status === status)
    .sort((a, b) => a.createdAt.localeCompare(b.createdAt) || a.id.localeCompare(b.id));
  const listed = params.order === "desc" ? asc.reverse() : asc;
  const cursor = params.order === "desc" ? params.before : params.after;
  const from = cursor ? listed.findIndex((i) => i.id === cursor) + 1 : 0;
  const limit = params.limit ?? 50;
  const page = listed.slice(from, from + limit);
  return { feedback: page, nextCursor: from + limit < listed.length ? page.at(-1)!.id : null };
}

const wait = (ms: number) => new Promise((r) => setTimeout(r, ms));
const later = (fn: () => void, ms: number) => void setTimeout(fn, ms);

/** The `dude.fixtures.run` states of agents' machine moves. */
const MACHINE_RUNS: readonly string[] = ["raised", "refused-platform", "refused-largest", "refused-moves", "conductor", "session", "start-over"];
/** The `dude.fixtures.run` states of a delivery held before its pull request. */
const HELD_RUNS: readonly string[] = ["held", "held-other", "held-feedback", "held-round-2"];

export class FixtureClient extends ApiClient {
  #scenario: ServerScenario;
  #servers: TaskServers;
  #logs: Record<string, ServerLogLine[]>;
  #recipes: Recipe[];
  #previews: PreviewSettings;
  /** Names and hints only: the fixture forgets a value once it has its hint, as the API never returns one. */
  #secrets: ProjectSecret[];
  #task: TaskDetail;
  #events: PersistedEvent[];
  #nav: NavProject[];
  #runPatch: Partial<RunDetail> = {};

  constructor(scenario: ServerScenario) {
    super({ apiKey: "fixtures" });
    this.#scenario = scenario;
    this.#servers = serversFor(scenario);
    this.#logs = logsFor(scenario);
    this.#recipes = [...serverRecipes];
    this.#previews = { image: null, imageId: null, egress: [...previewEgress], idleTimeoutMinutes: 15, firstWakeTimeoutMinutes: 15, wakeTimeoutMinutes: 5, machineSize: null, autoTaskPreview: false, disposableEngineStore: false };
    this.#secrets = [
      { name: "DATABASE_SEED_URL", recipients: ["previews"], hint: "8a1c", updatedAt: new Date(Date.now() - 14 * 864e5).toISOString(), updatedBy: { id: PEOPLE[1]?.id ?? YOU, name: PEOPLE[1]?.name ?? PEOPLE[0]!.name } },
      { name: "SEED_LLM_KEY", recipients: ["previews"], hint: "3f9a", updatedAt: new Date(Date.now() - 2 * 36e5).toISOString(), updatedBy: { id: YOU, name: PEOPLE[0]!.name } },
    ];
    const base = taskFor(scenario);
    this.#task = base;
    this.#events = eventsFor(scenario);
    const as = localStorage.getItem(RUN_KEY);
    if (as === "paused" || as === "preview") {
      const patch: Partial<RunDetail> = as === "paused" ? { status: "paused" } : { kind: "preview", phase: null, role: null };
      this.#runPatch = patch;
      this.#task = { ...this.#task, runs: this.#task.runs.map((r) => (r.id === RUN_ID ? { ...r, ...patch } : r)) };
      // A preview has no agent: nothing of the implementer's conversation.
      if (as === "preview") this.#events = this.#events.filter((e) => e.runId !== RUN_ID || e.eventType === "run.created" || e.eventType === "run.started");
    }
    if (as === "aborted" || as === "failed" || as === "restarted") this.#stop(as);
    // An earlier attempt's branch to read: the task started over (as `restarted`).
    else if (branchState() === "older") this.#stop("restarted");
    if (as === "stalled") this.#stall();
    if (as === "refused") this.#refuse();
    if (as !== null && MACHINE_RUNS.includes(as)) this.#raise(as);
    if (as === "peers") this.#coordinate();
    if (as === "comment" || as === "comment-restart" || as === "comment-off") this.#commentable(as);
    if (as !== null && HELD_RUNS.includes(as)) this.#hold(as);
    if (as !== null && (OVERVIEW_VIEWS as readonly string[]).includes(as)) this.#overview(as as OverviewView);
    this.#nav = navigationFor(scenario);
    if (as === "asks") this.#nav = withViewerAsks(this.#nav);
    if (this.#held) this.#nav = this.#nav.map((p) => ({ ...p, epics: p.epics?.map((e) => ({ ...e,
      tasks: e.tasks.map((t) => (t.id === TASK_ID ? { ...t, heldForReview: true, waitingFor: READY_FOR_REVIEW_WAITING } : t)) })) }));
    // Waiting on a peer, the implementer's row says on whom, as the tree's read does.
    if (this.#peers) this.#nav = this.#nav.map((p) => ({ ...p, epics: p.epics?.map((e) => ({ ...e, tasks: e.tasks.map((t) => (t.id !== TASK_ID ? t : {
      ...t, runs: t.runs?.map((a) => ({ ...a, sessions: a.sessions.map((s) => (s.id === RUN_ID ? { ...s, activity: "Waiting on WC-212" } : s)) })) })) })) }));
    // The tree and the board say what the task's page does.
    if (this.#task.status !== base.status) this.#nav = this.#nav.map((p) => ({ ...p,
      epics: p.epics?.map((e) => ({ ...e, tasks: e.tasks.map((t) => (t.id === TASK_ID ? { ...t, status: this.#task.status, runs: undefined } : t)) })) }));
    ledger = (params) => this.ledgerFor(params);
  }

  /**
   * `dude.fixtures.run` = aborted | failed: the implementer stopped (by Ana,
   * or its host lost) and the task with it, kept to resume. `restarted`: a
   * task started over (data.ts's RESTART): attempt 1 ran its pipeline,
   * opened a pull request and was stopped at its fix by Ana; attempt 2's
   * fixer is at work, its own pull request open.
   */
  #stop(as: "aborted" | "failed" | "restarted") {
    if (as === "restarted") return this.#restart();
    const at = new Date(Date.now() - 95 * 60_000).toISOString();
    const stopped = { ...RUN_IMPLEMENT, status: as === "failed" ? "failed" : "aborted", endedAt: at, branch: "dude/task_wc214/attempt-1",
      error: as === "failed" ? "the agent's run ended before finishing its task: host lost" : null } as Run;
    this.#runPatch = { status: stopped.status, endedAt: at, error: stopped.error };
    this.#task = { ...this.#task, status: as === "failed" ? "failed" : "aborted", runs: [stopped] };
    this.#recovery = { taskId: TASK_ID, actions: ["resume", "retry", "restart"], attempt: 1,
      keptUntil: new Date(Date.now() + 6 * 24 * 3600_000).toISOString() };
    const ana = { type: "human" as const, id: "u_ana", name: "Ana Ribeiro" };
    const extra: PersistedEvent[] = [];
    const push = (eventType: string, payload: Record<string, unknown>, actor: PersistedEvent["actor"], runId: string | null) =>
      extra.push({ ...this.#events[0]!, cursor: 10_000 + extra.length, eventId: `evt_stop_${extra.length}`, eventType,
        occurredAt: at, runId, actor, payload });
    if (as === "failed") push("run.failed", { status: "failed", error: stopped.error }, { type: "system", id: "dude" }, RUN_ID);
    else push("run.aborted", { reason: "It's rewriting the checkout's routing — that's not what we asked for." }, ana, RUN_ID);
    this.#events = [...this.#events, ...extra];
  }

  /** The task started over: two attempts, each with its Runs, pull request, findings and files, and the ledger of both. */
  #restart() {
    this.#restarted = true;
    this.#task = { ...this.#task, status: "running", runs: RESTARTED_RUNS };
    const minAgo = (m: number) => new Date(Date.now() - m * 60_000).toISOString();
    const ana = { type: "human" as const, id: "u_ana", name: "Ana Ribeiro" };
    const me = { type: "human" as const, id: YOU, name: "Márcio Martins" };
    const dude = { type: "system" as const, id: "dude" };
    const agent = (id: string) => ({ type: "agent" as const, id });
    // [when, type, payload, actor, Run]: the persons' acts on no Run fall on either side of the start over.
    type Act = [string, string, Record<string, unknown>, PersistedEvent["actor"], string | null];
    const acts: Act[] = [
      ...RESTARTED_RUNS.map((r): Act => [r.createdAt, "run.created", { phase: r.phase, role: r.role }, dude, r.id]),
      [minAgo(170), "artifact.created", { artifactId: "art_a1_notes", name: "notes/routing.md" }, agent(RUN_ID), RUN_ID],
      [minAgo(141.5), "review.completed", { phase: "review", count: 3 }, agent("run_a1_review"), "run_a1_review"],
      [minAgo(129), "pull_request.opened", { number: 478, repo: "example/web-console", url: RESTARTED_PULL_REQUESTS[0]!.url }, dude, null],
      [minAgo(112), "task.decided", { action: "retry", note: "Fix the CI first." }, me, null],
      [minAgo(97), "run.aborted", { reason: RESTART.abortReason }, ana, "run_a1_fix"],
      [minAgo(RESTART.setAsideMin), "task.recovered", { action: "restart", attempt: 2, note: RESTART.note }, me, null],
      [minAgo(RESTART.setAsideMin - 0.1), "pull_request.closed", { number: 478, repo: "example/web-console" }, dude, null],
      [minAgo(60), "artifact.created", { artifactId: "art_a2_notes", name: "notes/form-split.md" }, agent("run_attempt2"), "run_attempt2"],
      [minAgo(50), "task.owner_changed", { to: YOU }, ana, null],
      [minAgo(41.5), "review.completed", { phase: "review", count: 0 }, agent("run_a2_review"), "run_a2_review"],
      [minAgo(31), "pull_request.opened", { number: 483, repo: "example/web-console", url: RESTARTED_PULL_REQUESTS[1]!.url }, dude, null],
    ];
    const extra = acts.sort((a, b) => a[0].localeCompare(b[0])).map(([occurredAt, eventType, payload, actor, runId], i): PersistedEvent => ({
      ...this.#events[0]!, cursor: 10_000 + i, eventId: `evt_restart_${i}`, eventType, occurredAt, runId, sessionId: runId ? `${runId}-s` : null, actor, payload }));
    // The task's creation, then both attempts: none of scenario a's single implementer.
    this.#events = [this.#events[0]!, ...extra];
  }

  #restarted = false;
  #recovery: RecoveryOptions | null = null;

  /**
   * `dude.fixtures.run` = raised: the implementer asked for XL in the
   * highmem pool and is moving there; the fixer follows it. refused-platform,
   * refused-largest, refused-moves: its requests refused (then, for the
   * platform, its move to Large). conductor: the task's conductor moving to
   * Large. session: a brainstorm session (`#/sessions/ssn_invoices`) moving
   * to XL. start-over: attempt 2's implementer on Large, raised in attempt 1.
   * The task detail, the Runs' machines and the ledger are in the shapes the
   * API and the orchestrator write (data.ts).
   */
  #raise(as: string) {
    const last = this.#events.at(-1)!;
    if (as === "conductor") {
      const c = conductorMove(last);
      this.#task = { ...this.#task, runs: [...this.#task.runs, c.run], agentMachines: c.agentMachines };
      this.#events = [...this.#events, ...c.events];
      return;
    }
    if (as === "session") {
      const s = sessionMove(last);
      this.#session = s.detail;
      this.#events = [...this.#events, ...s.events];
      return;
    }
    if (as === "start-over") {
      this.#restart();
      const r = startOverRaise();
      this.#task = { ...this.#task, runs: this.#task.runs.map((run) => (run.id === r.runId ? { ...run, machine: r.machine } : run)), agentMachines: r.agentMachines };
      return;
    }
    const move = as === "raised" ? raisedMove(last) : refusedMove(last, as as RefusedMachineView);
    this.#runPatch = { machine: move.machine };
    this.#task = { ...this.#task, runs: this.#task.runs.map((r) => (r.id === RUN_ID ? { ...r, machine: move.machine } : r)),
      agentMachines: move.agentMachines };
    this.#events = [...this.#events, ...move.events];
  }

  #session: SessionDetail | null = null;

  override getSession(id: string): Promise<SessionDetail> {
    if (localStorage.getItem(RUN_KEY) === "org-sessions" && ORG_SESSIONS[id]) return Promise.resolve(ORG_SESSIONS[id]);
    const proposals = proposalsCase(localStorage.getItem(RUN_KEY));
    if (proposals && id === PROPOSALS_SESSION) return Promise.resolve(proposalsSession(proposals));
    return this.#session && id === this.#session.session.id ? Promise.resolve(this.#session)
      : Promise.reject(new ApiError(404, "not_found", "No such session."));
  }

  override async resetSessionMachine(_id: string, note = ""): Promise<{ ok: true; moved: boolean }> {
    await wait(300);
    if (note.trim() === "fail") throw new ApiError(409, "pending", "a machine move is under way");
    if (!this.#session?.agentMachines.length) throw new ApiError(404, "not_found", "nothing is raised");
    this.#session = { ...this.#session, agentMachines: [] };
    return { ok: true, moved: true };
  }

  override async resetTaskMachine(_id: string, role: string, note = ""): Promise<{ ok: true; moved: boolean }> {
    await wait(300);
    if (note.trim() === "fail") throw new ApiError(409, "pending", "a machine move is under way");
    if (!this.#task.agentMachines.some((m) => m.role === role)) throw new ApiError(404, "not_found", "nothing is raised");
    this.#task = { ...this.#task, agentMachines: this.#task.agentMachines.filter((m) => m.role !== role) };
    return { ok: true, moved: true };
  }

  /**
   * `dude.fixtures.run` = comment: the task's branch preview is up, its
   * `web` server ready with the comment tool on its pages, and Ana has a
   * comment submitted on its home page. `comment-restart`: web serves its
   * pages without the tool yet (needsRestart); `comment-off`: this dude
   * sets no auth.public_url. `dude.fixtures.previewUrl` names web's URL (a
   * local page in the browser checks).
   */
  #commentable(as: string) {
    const url = localStorage.getItem("dude.fixtures.previewUrl") ?? `https://web-p8d2wq5nzr7m4kx1.${PREVIEW_DOMAIN}`;
    const commenting = as === "comment-off" ? { available: false as const, reason: "public_url" as const } : { available: true as const };
    const ready = new Date(Date.now() - 6 * 60_000).toISOString();
    this.#servers = {
      run: { ...previewRun, id: RUN_ID, previewStage: "ready", luxState: "running", wakeable: true, parksAfterMinutes: 15 },
      servers: [
        { ...server("web", 3000, { state: "ready", since: ready, readySince: ready, fromSpec: true }), url, serverState: "ready", commenting, needsRestart: as === "comment-restart" },
        { ...server("api", 8080, { state: "ready", since: ready, readySince: ready, fromSpec: true }), serverState: "ready", commenting, needsRestart: false },
      ],
      moved: null, recipes: [...serverRecipes], preview: null,
    };
    const ana = PEOPLE[1]!;
    const at = new Date(Date.now() - 42 * 60_000).toISOString();
    this.feedbackItems.push({ id: "fbk_ana", taskId: TASK_ID, attempt: 1, batchId: "fb_b0", author: { id: ana.id, name: ana.name },
      body: "The heading wraps after “hello,” at 1280px. Keep it on one line on desktop.",
      anchor: { kind: "preview", url: `${url}/`, viewport: { width: 1280, height: 720 }, selector: "main > section.hero > h1", text: "Say hello, in their language" },
      status: "open", deliveredRunId: null, resolvedCommit: null, resolutionPending: false, outdated: false, routedTo: "workflow",
      submittedAt: at, createdAt: at, updatedAt: at, history: [] });
  }

  /** Uploads kept in memory: the picture a preview comment carries, read back as it was sent. */
  #uploads = new Map<string, Blob>();
  override async uploadAttachment(_taskId: string, image: { name: string; original: Blob; delivered: Blob }) {
    const id = `att_fx${this.#uploads.size + 1}`;
    this.#uploads.set(id, image.delivered);
    return { id, name: image.name, contentType: image.delivered.type as "image/png", width: 1, height: 1, bytes: image.delivered.size,
      original: { contentType: image.original.type as "image/png", width: 1, height: 1, bytes: image.original.size } };
  }
  override async attachment(id: string): Promise<Blob> {
    const b = this.#uploads.get(id);
    if (!b) throw new ApiError(404, "not_found", `attachment ${id} not found`);
    return b;
  }

  /** The fixture task, when its preview's web server is at `origin`. */
  override async previewServerAt(origin: string) {
    // A branch preview of the project Servers page's world.
    for (const run of runningRuns()) {
      const at = run.kind === "preview" ? run.servers.find((s) => s.url && new URL(s.url).origin === origin) : undefined;
      if (at) return { kind: "branch" as const, organizationId: ORG.id, organizationSlug: ORG.id, projectId: PROJECT.id, previewRunId: run.id, branch: run.branch ?? "", server: at.name };
    }
    const web = this.#servers.servers.find((s) => s.name === "web" && s.url && new URL(s.url).origin === origin);
    if (this.#servers.run?.kind !== "preview" || !web) throw new ApiError(404, "not_found", `no task of yours has a preview at ${origin}`);
    // The fixtures' organisation has no slug: its id stands for one, as membershipsOf reads it.
    return { organizationSlug: ORG.id, taskId: TASK_ID, taskKey: this.#task.key ?? "", server: web.name };
  }

  /** The project Servers page's read: the mockup's Runs, or `?servers=` none, failed, loading. */
  override async runningServers(_projectId: string) {
    const as = localStorage.getItem(SERVERS_KEY);
    await wait(150);
    if (as === "loading") return new Promise<never>(() => {});
    if (as === "failed") throw new ApiError(503, "unavailable", "the orchestrator did not answer");
    const runs = as === "none" ? [] : runningRuns();
    if (this.#kaiSubmitted) {
      const web = runs[0]!.servers[0]!;
      runs[0]!.servers[0] = { ...web, feedback: { ...web.feedback, open: web.feedback.open + 1, authors: web.feedback.authors + 1 } };
    }
    return { runs };
  }

  #kaiSubmitted = false;
  #kaiScheduled = false;

  override async previewFeedback(runId: string, server: string, params: { status?: "open" | "resolved" | "all"; after?: string; before?: string; order?: "asc" | "desc"; limit?: number } = {}) {
    await wait(120);
    // `?servers=live`: Kai submits from his own window a moment after the list is first read, and the stream says so.
    if (localStorage.getItem(SERVERS_KEY) === "live" && !this.#kaiScheduled && runId === "run_pv_checkout" && server === "web") {
      this.#kaiScheduled = true;
      later(() => {
        this.#kaiSubmitted = true;
        emit({ eventType: EventTypes.PreviewFeedbackSubmitted, occurredAt: new Date().toISOString(), organizationId: ORG.id, projectId: PROJECT.id,
          taskId: null, runId: null, sessionId: null, workflowRunId: null, actor: { type: "person", id: "u_kai" }, source: "control-plane",
          correlationId: null, causationId: null, payload: { feedbackId: "fbi_pf_new", previewRunId: runId, server, status: "open" } });
      }, 1200);
    }
    const all = [...this.#submitted.filter((i) => i.previewRunId === runId && i.serverName === server),
      ...(this.#kaiSubmitted && runId === "run_pv_checkout" && server === "web" ? [KAI_SUBMIT()] : []), ...previewFeedbackFor(runId, server)];
    return pagePreviewFeedback(all, params);
  }

  override async serverFeedback(taskId: string, origin: string) {
    await wait(120);
    const feedback = taskId === TASK_ID && origin === TASK_WEB ? taskServerFeedback() : [];
    return { feedback, blocking: feedback.filter((i) => feedbackHolds(i.status, i.resolutionPending)).length };
  }

  /** A branch preview server of the Servers page's world, when it is at `origin`. */
  override async validatePreviewServer(runId: string, server: string, origin: string) {
    const run = runningRuns().find((r) => r.id === runId && r.kind === "preview");
    const at = run?.servers.find((s) => s.name === server && s.url && new URL(s.url).origin === origin);
    if (!run || !at) throw new ApiError(404, "not_found", "This preview ended. Open the new preview and connect again.");
    return { kind: "branch" as const, organizationId: ORG.id, organizationSlug: ORG.id, projectId: PROJECT.id, previewRunId: runId, branch: run.branch ?? "", server };
  }

  #submitted: PreviewFeedbackItem[] = [];
  override async submitPreviewFeedback(runId: string, server: string, input: { body: string; anchor: OverlayAnchor & { attachmentId?: string }; submissionKey: string }) {
    const known = this.#submitted.find((i) => i.id === `fbi_fx_${input.submissionKey}`);
    if (known) return known;
    const item: PreviewFeedbackItem = { id: `fbi_fx_${input.submissionKey}`, projectId: PROJECT.id, previewRunId: runId, serverName: server,
      author: { id: YOU, name: PEOPLE[0]!.name }, body: input.body, anchor: input.anchor, captureSha: null, status: "open",
      createdAt: new Date().toISOString(), resolvedAt: null, resolvedBy: null, resolutionNote: "", history: [] };
    this.#submitted.push(item);
    return item;
  }

  override async uploadPreviewAttachment(_runId: string, _server: string, image: { bytes: Uint8Array; type: string }) {
    const id = `att_fx${this.#uploads.size + 1}`;
    this.#uploads.set(id, new Blob([image.bytes as BlobPart], { type: image.type }));
    return id;
  }

  /**
   * `dude.fixtures.run` = stalled: the implementer of a plain delivery has
   * made no progress for its time limit, and its owner was told (data.ts's
   * STALLED_TEXT); Restart puts a fresh one in its place, Leave it hides
   * the banner.
   */
  #stall() {
    const at = new Date(Date.now() - 4 * 60_000).toISOString();
    const stalled = { at, text: STALLED_TEXT, owner: true, left: false };
    this.#task = { ...this.#task, runs: this.#task.runs.map((r) => (r.id === RUN_ID ? { ...r, stalled } : r)) };
    this.#events = [...this.#events, { ...this.#events[0]!, cursor: 10_000, eventId: "evt_stalled", eventType: "run.stalled",
      occurredAt: at, runId: RUN_ID, actor: { type: "system", id: "dude" }, payload: { conducted: false, text: STALLED_TEXT } }];
  }

  /**
   * `dude.fixtures.run` = held | held-other | held-feedback | held-round-2:
   * Deliver held before the pull request on Ask me first, for you, for
   * another owner, sent back with your feedback, and back after it.
   */
  #hold(as: string) {
    const ago = (ms: number) => new Date(Date.now() - ms).toISOString();
    const head = "dude/wc-214-checkout-steps";
    const hold = { round: as === "held-round-2" ? 2 : 1, commitsSince: as === "held-round-2" ? 3 : null, since: ago(22 * 60_000),
      sentBack: as === "held-feedback",
      repos: [{ name: "web", head, base: "main", additions: 412, deletions: 38 }, { name: "api", head, base: "main", additions: 96, deletions: 4 }] };
    const feedback = (id: string, body: string, status: FeedbackItem["status"], resolvedCommit: string | null): FeedbackItem => ({
      id, taskId: TASK_ID, attempt: 1, batchId: "fb_held", author: { id: YOU, name: PEOPLE[0]!.name }, body, anchor: { kind: "general" },
      status, deliveredRunId: null, resolvedCommit, resolutionPending: false, outdated: false, routedTo: "workflow",
      submittedAt: ago(15 * 60_000), createdAt: ago(16 * 60_000), updatedAt: ago(5 * 60_000), history: [] });
    this.#held = true;
    this.#task = { ...this.#task, status: as === "held-feedback" ? "running" : "awaiting_input", decider: "policy", source: null,
      awaitingDecision: as === "held-feedback" ? null : { point: "before_pull_request" } as TaskDetail["awaitingDecision"],
      pullRequestChoice: "ask", pullRequestOpened: false, hold,
      ...(as === "held-other" ? { owner: { id: "u_ana", name: "Ana Ribeiro", photoUrl: null, online: true } } : {}) } as TaskDetail;
    if (as === "held-feedback") this.feedbackItems.push(
      feedback("fbk_h1", "Keep Invoice for annual plans only.", "delivered", null),
      feedback("fbk_h2", "The step labels should match the funnel event names.", "delivered", null));
    if (as === "held-round-2") this.feedbackItems.push(feedback("fbk_h1", "Keep Invoice for annual plans only.", "resolved", "9a1c07e55"));
  }

  #held = false;

  /**
   * `dude.fixtures.run` = reviewing | question | ready | new: the Overview's
   * states. reviewing: the pipeline done to the simplifier, #482 open with
   * checks running, two reviewers at work on its head. question: the
   * implementer at work asks Márcio a question. ready: #482 approved, its
   * checks passing, nothing running. new: a policy task nothing has started.
   */
  #overview(view: OverviewView) {
    this.#view = view;
    const status: TaskDetail["status"] = view === "new" ? "queued" : view === "question" ? "awaiting_input" : view === "ready" ? "ready_to_merge" : "review";
    this.#task = { ...this.#task, status, runs: overviewRuns(view), pullRequestOpened: view === "reviewing" || view === "ready" };
    this.#events = overviewEvents(view, this.#events[0]!);
  }

  #view: OverviewView | null = null;

  /**
   * `dude.fixtures.run` = refused: the implementer's `uv sync` failed on a
   * host lux refused it, which the Run says (agent.network.refused): the
   * call carries the note with Allow.
   */
  #refuse() {
    const at = (ago: number) => new Date(Date.now() - ago).toISOString();
    const base = { ...this.#events[0]!, runId: RUN_ID, actor: { type: "system" as const, id: "dude" } };
    this.#events = [...this.#events,
      { ...base, cursor: 10_000, eventId: "evt_refused_call", eventType: "agent.tool.called", occurredAt: at(9_000),
        payload: { tool: "bash", callId: "c_uv", input: { command: "uv sync --dev" }, title: "uv sync --dev" } },
      { ...base, cursor: 10_001, eventId: "evt_refused", eventType: "agent.network.refused", occurredAt: at(8_500),
        payload: { name: "files.pythonhosted.org", role: "implementer" } },
      { ...base, cursor: 10_002, eventId: "evt_refused_done", eventType: "agent.tool.completed", occurredAt: at(8_000),
        payload: { tool: "bash", callId: "c_uv", status: "completed", exitCode: 1, output: { head:
          "error: Failed to download idna==3.19\n  cause: Failed to fetch: https://files.pythonhosted.org/packages/57/b0/idna-3.19-py3-none-any.whl\n  cause: dns error\n" } } },
    ];
  }

  /**
   * `dude.fixtures.run` = peers: the epic's tasks' agents coordinate
   * (peers.ts). The implementer's ledger gains its peer events, in time
   * order, and ends waiting on WC-212; an ended conductor on the task
   * carries the epic's digest in its briefing.
   */
  #coordinate() {
    this.#peers = true;
    this.#task = { ...this.#task, runs: [...this.#task.runs, CONDUCTOR_RUN] };
    const all = [...this.#events.filter((e) => e.runId !== RUN_ID || e.eventType !== "agent.tool.completed" || e.payload?.callId !== "c5"),
      ...implementerPeerEvents(), ...conductorEvents()];
    // One ledger, by time, numbered as the backend numbers it.
    this.#events = all.sort((a, b) => a.occurredAt.localeCompare(b.occurredAt) || a.cursor - b.cursor)
      .map((e, i) => ({ ...e, cursor: i + 1, eventId: `evt_${(i + 1).toString().padStart(4, "0")}` }));
  }

  #peers = false;
  #notes: EpicNotes = PEER_NOTES;

  override epicNotes(epicId: string): Promise<EpicNotes> {
    return Promise.resolve(this.#peers && epicId === EPIC.id ? this.#notes : { epicId, limit: EPIC_NOTES_MAX, current: [], history: [], live: 0 });
  }
  override epicThreads(epicId: string): Promise<EpicThreads> {
    return Promise.resolve(this.#peers && epicId === EPIC.id ? PEER_THREADS : { epicId, threads: [], waiting: 0 });
  }
  override epicWaiting(epicId: string): Promise<{ epicId: string; waiting: number }> {
    return Promise.resolve({ epicId, waiting: this.#peers && epicId === EPIC.id ? PEER_THREADS.waiting : 0 });
  }
  override epicPeers(epicId: string): Promise<EpicPeers> {
    return Promise.resolve(this.#peers && epicId === EPIC.id ? PEER_STATES : { epicId, tasks: [] });
  }
  /** A person's pin, as the orchestrator answers it: past the limit refused, a replace retiring the note it names. */
  override async pinEpicNote(epicId: string, input: PinNoteInput): Promise<PinnedNote> {
    await wait(120);
    const notes = this.#notes;
    if (!input.replaces && notes.current.length >= notes.limit) throw new ApiError(409, "note_limit", `The epic has ${notes.limit} notes; replace or retire one first.`);
    const old = input.replaces ? notes.current.find((n) => n.n === input.replaces) : undefined;
    if (input.replaces && !old) throw new ApiError(409, "note_not_current", `Note ${input.replaces} is no longer current.`);
    const now = new Date().toISOString();
    const n = Math.max(0, ...[...notes.current, ...notes.history].map((x) => x.n)) + 1;
    const pinned: EpicNote = { id: `en_fx_${n}`, n, text: input.text, createdAt: now, replaces: old?.n ?? null, replacedBy: null, retired: null, readBy: 0,
      by: { kind: "person", label: PEOPLE[0]!.name, runId: null, task: null, personId: YOU, fromSessionId: null } };
    this.#notes = { ...notes,
      current: [...notes.current.filter((x) => x !== old), pinned],
      history: old ? [{ ...old, replacedBy: { n, at: now } }, ...notes.history] : notes.history };
    return { id: pinned.id, n, ...(old ? { replaces: old.n } : {}), told: notes.live, current: [] };
  }
  override async retireEpicNote(_epicId: string, n: number): Promise<NoteRecord> {
    await wait(100);
    const old = this.#notes.current.find((x) => x.n === n);
    if (!old) throw new ApiError(409, "note_not_current", `Note ${n} is no longer current.`);
    const now = new Date().toISOString();
    this.#notes = { ...this.#notes, current: this.#notes.current.filter((x) => x !== old),
      history: [{ ...old, retired: { by: { personId: YOU, name: PEOPLE[0]!.name }, at: now } }, ...this.#notes.history] };
    return { id: old.id, n, text: old.text, by: old.by.label, at: old.createdAt, retiredAt: now, retiredBy: PEOPLE[0]!.name };
  }

  override async restart(runId: string, note: string): Promise<{ runId: string; replaced: string }> {
    await wait(150);
    const fresh = `${runId}_again`;
    const old = this.#task.runs.find((r) => r.id === runId)!;
    this.#task = { ...this.#task, runs: [
      { ...old, id: fresh, status: "pending", stalled: null, createdAt: new Date().toISOString(), startedAt: null },
      ...this.#task.runs.map((r) => (r.id === runId ? { ...r, status: "aborted" as const, stalled: null, replacedBy: fresh,
        endedAt: new Date().toISOString() } : r)),
    ] };
    this.#events = [...this.#events, { ...this.#events[0]!, cursor: 10_001, eventId: "evt_restarted", eventType: "run.restarted",
      occurredAt: new Date().toISOString(), runId, actor: { type: "human", id: YOU, name: "Márcio Martins" },
      payload: { from: runId, to: fresh, note, phase: old.phase } }];
    return { runId: fresh, replaced: runId };
  }

  override async leaveStalled(runId: string): Promise<{ runId: string; left: true }> {
    await wait(100);
    this.#task = { ...this.#task, runs: this.#task.runs.map((r) => (r.id === runId && r.stalled ? { ...r, stalled: { ...r.stalled, left: true } } : r)) };
    return { runId, left: true };
  }

  override recoveryOptions(): Promise<RecoveryOptions> {
    return Promise.resolve(this.#recovery ?? { taskId: TASK_ID, actions: [], attempt: 1, keptUntil: null });
  }

  override async recover(_taskId: string, action: RecoverAction, _note = "", _start: { override?: true; decider?: "policy" | "conductor" } = {}): Promise<{ action: RecoverAction }> {
    await wait(150);
    this.#recovery = null;
    this.#task = { ...this.#task, status: "running" };
    return { action };
  }

  // Stop, as the orchestrator does it (api/stop.go): every live Run aborted, the task aborted; or the next attempt started.
  override async stopTask(_taskId: string, stop: StopRequest): Promise<StopResult> {
    await wait(150);
    const t = this.#task;
    if (["received", "intake", "awaiting_confirmation", "queued", "done", "aborted", "failed"].includes(t.status)) {
      throw new ApiError(409, "not_in_progress", `task ${t.id} is ${t.status}: only a task in progress can be stopped`);
    }
    const now = new Date().toISOString();
    const runs = t.runs.map((r) => (TERMINAL_RUN_STATUSES.includes(r.status) ? r : { ...r, status: "aborted" as const, endedAt: now }));
    if (!stop.andRestart) {
      this.#task = { ...t, runs, status: "aborted" };
      this.#recovery = { taskId: t.id, actions: ["resume", "retry", "restart"], attempt: Math.max(1, ...runs.map((r) => r.attempt)), keptUntil: null };
      return { taskId: t.id, status: "aborted" };
    }
    const attempt = Math.max(1, ...runs.map((r) => r.attempt)) + 1;
    this.#task = { ...t, runs, status: "running", decider: stop.decider ?? t.decider };
    return { taskId: t.id, status: "running", attempt };
  }

  // Lifecycle, as the orchestrator answers it (delivery/lifecycle_write.go): the same refusals, by code.
  #lifecycleEvent(eventType: string, payload: Record<string, unknown>, causationId: string | null = null): string {
    const cursor = (this.#events.at(-1)?.cursor ?? 10_000) + 1;
    const eventId = `evt_life_${cursor}`;
    this.#events = [...this.#events, { ...this.#events[0]!, cursor, eventId, eventType, occurredAt: new Date().toISOString(), runId: null,
      actor: { type: "human", id: YOU, name: "Márcio Martins" }, causationId, payload }];
    return eventId;
  }
  #closeHere(d: CloseDecision, andArchived: boolean): string {
    const t = this.#task;
    if (t.archivedAt) throw new ApiError(409, "archived", `${t.key} is archived: unarchive it first.`);
    // What is live stops with the close, nothing kept.
    const now = new Date().toISOString();
    const stopped = t.runs.filter((r) => !TERMINAL_RUN_STATUSES.includes(r.status)).map((r) => r.id);
    this.#task = { ...t, status: "aborted", resolution: d.resolution, duplicateOf: d.duplicateOf ?? null,
      runs: t.runs.map((r) => (stopped.includes(r.id) ? { ...r, status: "aborted" as const, endedAt: now } : r)),
      closedBy: { id: YOU, name: PEOPLE[0]!.name, photoUrl: null, online: true } };
    return this.#lifecycleEvent(EventTypes.TaskClosed, { resolution: d.resolution, ...(d.duplicateOf ? { duplicateOf: d.duplicateOf } : {}),
      ...(d.note ? { note: d.note } : {}), ...(andArchived ? { andArchived: true } : {}), ...(stopped.length ? { stopped } : {}),
      ...(d.closePullRequest !== undefined ? { pullRequestCloseRequested: d.closePullRequest } : {}) });
  }
  override async closeTask(_taskId: string, d: CloseDecision): Promise<unknown> {
    await wait(150);
    if (lifecycleEnded(this.#task.status, this.#task.resolution)) throw new ApiError(409, "conflict", `${this.#task.key} has already ended.`);
    this.#closeHere(d, false);
    return { resolution: d.resolution };
  }
  override async reopenTask(_taskId: string): Promise<unknown> {
    await wait(150);
    const t = this.#task;
    if (t.archivedAt) throw new ApiError(409, "archived", `${t.key} is archived. ${UNARCHIVE_FIRST}.`);
    if (!closedBy(t.resolution)) throw new ApiError(409, "conflict", `${t.key} isn't closed: there is nothing to reopen.`);
    this.#lifecycleEvent(EventTypes.TaskReopened, { was: t.resolution });
    this.#task = { ...t, status: "received", resolution: null, duplicateOf: null, closedBy: null };
    return { status: "received" };
  }
  override async archiveTask(_taskId: string, d?: CloseDecision): Promise<unknown> {
    await wait(150);
    const t = this.#task;
    if (t.archivedAt) throw new ApiError(409, "conflict", `${t.key} is already archived.`);
    let cause: string | null = null;
    if (!lifecycleEnded(t.status, t.resolution)) {
      if (!d?.resolution) throw new ApiError(409, "not_ended", `${t.key} hasn't ended: archiving it needs a resolution.`);
      cause = this.#closeHere(d, true);
    }
    this.#task = { ...this.#task, archivedAt: new Date().toISOString(), archivedBy: { id: YOU, name: PEOPLE[0]!.name, photoUrl: null, online: true } };
    this.#lifecycleEvent(EventTypes.TaskArchived, cause ? { viaClose: true } : {}, cause);
    return { key: t.key };
  }
  override async unarchiveTask(_taskId: string): Promise<unknown> {
    await wait(150);
    if (!this.#task.archivedAt) throw new ApiError(409, "conflict", `${this.#task.key} isn't archived.`);
    this.#task = { ...this.#task, archivedAt: null, archivedBy: null };
    this.#lifecycleEvent(EventTypes.TaskUnarchived, {});
    return {};
  }
  override archivedTasks(_projectId: string): Promise<{ tasks: TaskDetail[] }> {
    return Promise.resolve({ tasks: this.#task.archivedAt ? [this.#task] : [] });
  }

  /** The scope's events after a cursor, as the API and the stream's backfill both answer. A test's client adds its own. */
  protected ledgerFor({ runId, taskId, sessionId, automationRunId, after = 0 }: LedgerQuery): PersistedEvent[] {
    if (automationRunId) return automationActivity(automationRunId).filter((e) => e.cursor > after);
    if (sessionId && localStorage.getItem(RUN_KEY) === "org-sessions" && ORG_SESSIONS[sessionId]) {
      return orgSessionEvents().filter((e) => e.sessionId === sessionId && e.cursor > after);
    }
    if (sessionId === PROPOSALS_SESSION && proposalsCase(localStorage.getItem(RUN_KEY))) return proposalsEvents().filter((e) => e.cursor > after);
    return this.#events.filter((e) => e.cursor > after && (!runId || e.runId === runId) && (!taskId || e.taskId === taskId)
      && (!sessionId || e.sessionId === sessionId));
  }

  /** After a change a backend would announce: the stream says `servers.changed`. */
  #changed() {
    emit({
      eventType: "servers.changed",
      occurredAt: new Date().toISOString(),
      organizationId: ORG.id,
      projectId: PROJECT.id,
      taskId: TASK_ID,
      runId: this.#servers.run?.id ?? RUN_ID,
      sessionId: null,
      workflowRunId: null,
      actor: { type: "system", id: "dude" },
      source: "control-plane",
      correlationId: null,
      causationId: null,
      payload: { taskId: TASK_ID, runId: this.#servers.run?.id ?? RUN_ID },
    });
  }

  // -- reads --------------------------------------------------------------

  override listProjects() {
    return Promise.resolve({ projects: [PROJECT] });
  }
  override navigation() {
    return Promise.resolve({ projects: this.#nav });
  }
  // The mockups' world has no relations; a test's client adds its own.
  override relations(): Promise<TaskRelations> {
    return Promise.resolve({ blockedBy: [], blocks: [], related: [], duplicateOf: [], duplicatedBy: [], autoStart: null, owner: null });
  }
  override recentPullRequests() {
    if (this.#view) return Promise.resolve({ pullRequests: overviewPullRequests(this.#view) });
    return Promise.resolve({ pullRequests: this.#restarted ? RESTARTED_PULL_REQUESTS : this.#scenario === "d" && !this.#held ? [PULL_REQUEST] : [] });
  }
  // No workflow waits in the mockups' world: the request is accepted and nothing changes.
  override resolvePullRequestConflicts(id: string): ReturnType<ApiClient["resolvePullRequestConflicts"]> {
    return Promise.resolve({ pullRequestId: id, action: "resolve-conflicts" });
  }
  // The mockups' world has no brainstorm sessions; a test's client adds its own.
  override sessions(): Promise<SessionsList> {
    if (localStorage.getItem(RUN_KEY) === "org-sessions") return Promise.resolve(orgSessionsList());
    const proposals = proposalsCase(localStorage.getItem(RUN_KEY));
    if (proposals) return Promise.resolve(proposalsList(proposals));
    return Promise.resolve({ sessions: [], invitations: [], questions: [] });
  }
  // `dude.fixtures.run` = org-sessions: the sessions open to everyone (fixtures/orgSessions.ts); none otherwise.
  override openSessions(): Promise<OpenSessionsList> {
    return Promise.resolve(localStorage.getItem(RUN_KEY) === "org-sessions" ? openSessionsList() : { sessions: [], joined: 0 });
  }
  override sessionOpen(_id: string, open: boolean) {
    return Promise.resolve({ open });
  }
  // Nothing to open in the mockups' world: a session made here is refused, so the welcome shows its failure.
  override createSession(): ReturnType<ApiClient["createSession"]> {
    return Promise.reject(new ApiError(400, "fixtures", "Not in the fixtures."));
  }
  override listPullRequests(taskId: string) {
    if (this.#view) return Promise.resolve({ pullRequests: taskId === TASK_ID ? overviewPullRequests(this.#view) : [] });
    if (this.#restarted) return Promise.resolve({ pullRequests: taskId === TASK_ID ? RESTARTED_PULL_REQUESTS : [] });
    return Promise.resolve({ pullRequests: this.#scenario === "d" && taskId === TASK_ID && !this.#held ? [PULL_REQUEST] : [] });
  }
  override getTask(id: string): Promise<TaskDetail> {
    if (id !== TASK_ID) return Promise.reject(new ApiError(404, "not_found", "No such task."));
    // Pending checkout fixtures model a first writer before its first commit: no commit heads.
    return Promise.resolve(localStorage.getItem("dude.fixtures.checkout")
      ? { ...this.#task, runs: this.#task.runs.map((r) => ({ ...r, heads: {} })) } : this.#task);
  }
  override getRun(id: string): Promise<RunDetail> {
    const detail = runDetailFor(this.#scenario);
    return id === RUN_ID || this.#task.runs.some((r) => r.id === id)
      ? Promise.resolve({ ...detail, ...(id === RUN_ID ? this.#runPatch : {}), ...(this.#task.runs.find((r) => r.id === id) ?? {}) } as RunDetail)
      : Promise.reject(new ApiError(404, "not_found", "No such run."));
  }
  override getProject(id: string): Promise<ProjectDetail> {
    return id === PROJECT.id ? Promise.resolve(PROJECT) : Promise.reject(new ApiError(404, "not_found", "No such project."));
  }
  override sourceRepositories(_projectId: string) {
    return Promise.resolve({ repositories: PROJECT.repositories.map((r) => ({ id: r.id, name: r.name, writable: true })) });
  }
  override sourceBranches(_projectId: string, _repositoryId: string, q: string) {
    const all = ["main", "feature/greet", "stack/base", "stack/top"];
    return Promise.resolve({ branches: all.filter((b) => b.includes(q.toLowerCase())), more: false });
  }
  override events(params: LedgerQuery & { limit?: number }) {
    const events = this.ledgerFor(params);
    return Promise.resolve({ events, nextCursor: events.at(-1)?.cursor ?? params.after ?? 0 });
  }
  override listFindings(taskId: string) {
    // The reviewers' findings on the pipeline the Overview's views ran; ready, the open note was accepted.
    if (this.#view === "reviewing" || this.#view === "ready") {
      return Promise.resolve({ findings: taskId !== TASK_ID ? [] : this.#view === "ready" ? FINDINGS.map((f) => (f.status === "open" ? { ...f, status: "accepted" as const } : f)) : FINDINGS });
    }
    if (this.#restarted) return Promise.resolve({ findings: taskId === TASK_ID ? RESTARTED_FINDINGS : [] });
    return Promise.resolve({ findings: this.#scenario === "d" && taskId === TASK_ID ? FINDINGS : [] });
  }
  /** The reviewers' questions, settled in memory as the API settles them: only an open one changes. */
  #reviewQuestions: ReviewQuestion[] = REVIEW_QUESTIONS.map((q) => ({ ...q }));
  override reviewQuestions(taskId: string) {
    return Promise.resolve({ questions: !this.#restarted && this.#scenario === "d" && taskId === TASK_ID ? this.#reviewQuestions.map((q) => ({ ...q })) : [] });
  }
  #settleReviewQuestion(id: string, status: "answered" | "withdrawn", answer: string | null) {
    const q = this.#reviewQuestions.find((x) => x.id === id);
    if (!q) return Promise.reject(new ApiError(404, "not_found", `reviewer question ${id} not found`));
    if (q.status !== "open") return Promise.reject(new ApiError(409, "conflict", `reviewer question ${id} is ${q.status} already`));
    Object.assign(q, { status, answer, answeredBy: "person", answeredAt: new Date().toISOString() });
    return Promise.resolve({ id, status });
  }
  override answerReviewQuestion(id: string, answer: string) {
    return this.#settleReviewQuestion(id, "answered", answer) as Promise<{ id: string; status: "answered" }>;
  }
  override withdrawReviewQuestion(id: string, reason: string) {
    void reason;
    return this.#settleReviewQuestion(id, "withdrawn", null) as Promise<{ id: string; status: "withdrawn" }>;
  }
  /** People's feedback, kept in memory as the API keeps it: a draft listed to its author alone. */
  feedbackItems: FeedbackItem[] = [];
  #currentAttempt(): number {
    return Math.max(1, ...this.#task.runs.map((r) => r.attempt));
  }
  override feedback(taskId: string, attempt?: number): Promise<FeedbackList> {
    this.#seedBranchComments();
    const n = attempt ?? this.#currentAttempt();
    const feedback = this.feedbackItems.filter((i) => i.taskId === taskId && i.attempt === n && (i.status !== "draft" || i.author?.id === YOU));
    const blocking = feedback.filter((i) => feedbackHolds(i.status, i.resolutionPending)).length;
    return Promise.resolve({ feedback, blocking });
  }
  override async createFeedbackDraft(taskId: string, draft: FeedbackDraftInput): Promise<FeedbackItem> {
    if (draft.anchor.kind === "code" && draft.anchor.scope === "branch") return this.#branchDraft(taskId, draft);
    if (draft.anchor.kind === "code") throw new ApiError(400, "bad_request", "No diff in the fixtures.");
    const now = new Date().toISOString();
    const me = PEOPLE.find((p) => p.id === YOU)!;
    const item: FeedbackItem = { id: `fbk_${this.feedbackItems.length + 1}`, taskId, attempt: this.#currentAttempt(),
      batchId: null, author: { id: me.id, name: me.name }, body: draft.body, anchor: draft.anchor, status: "draft", deliveredRunId: null,
      resolvedCommit: null, resolutionPending: false, outdated: false, routedTo: null, submittedAt: null, createdAt: now, updatedAt: now, history: [] };
    this.feedbackItems.push(item);
    return item;
  }
  /** Fixture feedback writes use the same in-memory items as the reads and branch placements. */
  override async updateFeedbackDraft(id: string, draft: FeedbackDraftInput): Promise<FeedbackItem> {
    const item = this.feedbackItems.find((i) => i.id === id && i.status === "draft" && i.author?.id === YOU);
    if (!item) throw new ApiError(404, "not_found", "Draft not found");
    item.body = draft.body;
    item.updatedAt = new Date().toISOString();
    return item;
  }
  override async deleteFeedbackDraft(id: string): Promise<void> {
    this.feedbackItems = this.feedbackItems.filter((i) => i.id !== id || i.status !== "draft" || i.author?.id !== YOU);
  }
  #feedbackBatches = new Map<string, Awaited<ReturnType<ApiClient["submitFeedback"]>>>();
  override async submitFeedback(taskId: string, draftIds: ReadonlyArray<string>, key: string): ReturnType<ApiClient["submitFeedback"]> {
    const prior = this.#feedbackBatches.get(key);
    if (prior) return { ...prior, repeated: true };
    const items = draftIds.map((id) => this.feedbackItems.find((i) => i.id === id && i.taskId === taskId && i.author?.id === YOU && i.status === "draft"));
    if (items.some((i) => !i)) throw new ApiError(409, "conflict", "Some drafts are no longer available");
    const routedTo = this.#task.decider === "conductor" ? "conductor" as const : "workflow" as const;
    const batchId = `fbt_fixture_${this.#feedbackBatches.size + 1}`;
    for (const item of items) Object.assign(item!, { status: "open", batchId, routedTo, submittedAt: new Date().toISOString() });
    const out = { batchId, itemIds: [...draftIds], routedTo };
    this.#feedbackBatches.set(key, out);
    return out;
  }
  #feedbackAction(id: string, action: "reply" | "resolve" | "reopen", body = ""): Awaited<ReturnType<ApiClient["replyFeedback"]>> {
    const item = this.feedbackItems.find((i) => i.id === id);
    if (!item) throw new ApiError(404, "not_found", "Feedback not found");
    item.status = action === "resolve" ? "resolved" : action === "reopen" ? "open" : "replied";
    item.updatedAt = new Date().toISOString();
    item.history.push({ id: `fbh_fixture_${item.history.length}`, kind: action, body, commit: null, createdAt: item.updatedAt, personId: YOU, runId: null });
    return { itemId: id, action };
  }
  override async replyFeedback(id: string, body: string): ReturnType<ApiClient["replyFeedback"]> { return this.#feedbackAction(id, "reply", body); }
  override async resolveFeedback(id: string, note?: string): ReturnType<ApiClient["resolveFeedback"]> { return this.#feedbackAction(id, "resolve", note); }
  override async reopenFeedback(id: string, body?: string): ReturnType<ApiClient["reopenFeedback"]> { return this.#feedbackAction(id, "reopen", body); }

  override listArtifacts(): Promise<{ artifacts: Artifact[] }> {
    return Promise.resolve({ artifacts: this.#restarted ? RESTARTED_ARTIFACTS : [] });
  }
  override listVerification(): Promise<{ verifications: Verification[] }> {
    return Promise.resolve({ verifications: [] });
  }
  override listSessionArtifacts(): Promise<{ artifacts: Artifact[] }> {
    return Promise.resolve({ artifacts: [] });
  }
  // -- the task's branch (fixtures/branchDiff.ts; `?branch=`) ---------------------
  #branchSeeded = false;
  #seedBranchComments() {
    if (this.#branchSeeded) return;
    this.#branchSeeded = true;
    const state = branchState();
    if (state === "populated" || state === "updated" || state === "rebased" || state === "older") {
      this.feedbackItems.push(...branchComments(PEOPLE, this.#currentAttempt()));
    }
  }
  override taskBranchDiff(taskId: string, options: Parameters<ApiClient["taskBranchDiff"]>[1] = {}): ReturnType<ApiClient["taskBranchDiff"]> {
    this.#seedBranchComments();
    if (taskId !== TASK_ID) return Promise.reject(new ApiError(404, "not_found", `task ${taskId} not found`));
    try {
      const visible = this.feedbackItems.filter((i) => i.taskId === taskId && (i.status !== "draft" || i.author?.id === YOU));
      // A task no agent has worked on has pushed no branch: nothing to show, as the API says.
      if (this.#task.runs.length === 0) {
        const none = branchDiffFor(branchState(), 1, options, []);
        return Promise.resolve({ ...none, snapshot: null, newer: null, placements: [], pullRequest: null,
          availability: { state: "none", reason: "No branch yet. It is recorded once an agent commits." } });
      }
      const out = branchDiffFor(branchState(), this.#currentAttempt(), options, visible);
      if (options.files !== false) return Promise.resolve(out);
      // As the API with `files=0`: the snapshot without its files, no placements.
      const { placements: _placements, ...metadata } = out;
      const snapshot = out.snapshot ? (({ files: _files, ...rest }) => rest)(out.snapshot) : null;
      return Promise.resolve({ ...metadata, snapshot } as unknown as Awaited<ReturnType<ApiClient["taskBranchDiff"]>>);
    } catch (e) {
      const err = e as { status?: number; code?: string; message: string };
      return Promise.reject(new ApiError(err.status ?? 500, err.code ?? "fixtures", err.message));
    }
  }
  /** A draft on a branch snapshot, its anchor read from the snapshot as the API does. */
  #branchDraft(taskId: string, draft: FeedbackDraftInput): FeedbackItem {
    const a = draft.anchor;
    if (a.kind !== "code" || a.scope !== "branch") throw new ApiError(400, "bad_request", "not a branch anchor");
    const current = this.#currentAttempt();
    const snap = snapshots(current)[a.snapshotId];
    if (!snap) throw new ApiError(400, "bad_request", `snapshot ${a.snapshotId} is not a branch snapshot of this task`);
    if (snap.attempt !== current) throw new ApiError(409, "conflict", `snapshot ${a.snapshotId} is of attempt ${snap.attempt}, which is read-only`);
    if (a.diffChecksum !== snap.checksum) throw new ApiError(409, "conflict", `snapshot ${a.snapshotId} is not the diff you read: read it again`);
    const f = snap.files.find((x) => x.path === a.path);
    const lines = f?.hunks.find((h) => h.lines.some((l) => (a.side === "old" ? l.old : l.new) === a.startLine))?.lines ?? [];
    const n = (l: { old: number | null; new: number | null }) => (a.side === "old" ? l.old : l.new);
    const first = lines.findIndex((l) => n(l) === a.startLine);
    const last = lines.findIndex((l) => n(l) === a.endLine);
    if (!f || first < 0 || last < first) throw new ApiError(400, "bad_request", `lines ${a.startLine}-${a.endLine} (${a.side}) are not one range of ${a.path}'s diff`);
    const now = new Date().toISOString();
    const me = PEOPLE.find((p) => p.id === YOU)!;
    const item: FeedbackItem = { id: `fbk_${this.feedbackItems.length + 1}`, taskId, attempt: current, batchId: null,
      author: { id: me.id, name: me.name }, body: draft.body, status: "draft", deliveredRunId: null, resolvedCommit: null,
      resolutionPending: false, outdated: false, routedTo: null, submittedAt: null, createdAt: now, updatedAt: now, history: [],
      anchor: { kind: "code", scope: "branch", snapshotId: snap.id, attempt: snap.attempt, repo: snap.repository, path: a.path, side: a.side,
        startLine: a.startLine, endLine: a.endLine, baseSha: snap.mergeBaseSha, headSha: snap.headSha, targetRef: snap.targetRef,
        diffChecksum: snap.checksum, excerpt: lines.slice(first, last + 1).map((l) => ({ ...l })) } };
    this.feedbackItems.push(item);
    return item;
  }

  override taskMetrics(_taskId: string, attempt?: number): Promise<TaskMetrics> {
    if (this.#view) return Promise.resolve(overviewMetrics(this.#view));
    return Promise.resolve(this.#restarted ? restartedMetrics(attempt) : METRICS);
  }
  override githubSettings() {
    return Promise.resolve({ whoCanWake: "members" as const, openAs: "ready" as const, requestReviewFrom: "codeowners" as const, reviewLogins: [], mergeMethod: "squash" as const, whenBehind: "update" as const, fixRoundsPerPr: 5, checksFixRounds: 2, ciStuckMinutes: 30 });
  }
  override reviewerCandidates(_id: string | null, q: string): Promise<ReviewerCandidate[]> {
    const words = q.trim().toLowerCase();
    if (!words) return Promise.resolve(REVIEWERS.filter((r) => r.reason));
    return Promise.resolve(REVIEWERS.filter((r) => `${r.login} ${r.name ?? ""}`.toLowerCase().includes(words)).map(({ reason: _, ...r }) => r));
  }
  override listPeople(): Promise<{ people: Member[]; you: string }> {
    return Promise.resolve({ people: PEOPLE, you: YOU });
  }
  override me() {
    return Promise.resolve({ person: PEOPLE[0]!, organization: ORG });
  }
  /** As a key answers it: a member of the one organisation. */
  override gate(): Promise<MeAnswer> {
    return this.me();
  }
  /** The fixtures are one organisation: naming it changes nothing they answer. */
  override inOrganization(_organizationId: string): ApiClient {
    return this;
  }
  // -- settings: the network the pages change; the rest as data.ts has it --

  #orgEgress = [...SETTINGS.network.organizationEgress!];
  #projectEgress: string[] = [];
  #mode: AgentEgressMode = "add";
  #brainstormAnywhere = false;
  #refused = [...REFUSED];

  /** The settings, with the network as the API resolves it (routes/settings.ts network). */
  #settings(project: boolean): SettingsResponse {
    const runs = this.#mode === "only" ? this.#projectEgress : [...this.#orgEgress, ...this.#projectEgress];
    const effective = [...new Set(runs)];
    const own = project ? this.#projectEgress : this.#orgEgress;
    const { project: _, ...org } = SETTINGS;
    return {
      ...(project ? SETTINGS : org),
      network: {
        egress: { value: own, source: project && own.length ? "project" : "organization" },
        ...(project
          ? { mode: { value: this.#mode, source: this.#mode === "only" ? "project" : "organization" }, organizationEgress: this.#orgEgress }
          : { brainstorm: { anywhere: this.#brainstormAnywhere } }),
        operator: [], always: SETTINGS.network.always, effective: effective.includes("*") ? ["*"] : effective,
      },
    };
  }
  #patch(project: boolean, patch: SettingsPatch): SettingsResponse {
    const refused = patch.network?.egress?.map(egressProblem).find((p) => p !== null);
    if (refused) throw new ApiError(400, "invalid_request", `network.egress: ${refused}`);
    if (project && patch.network?.brainstorm !== undefined) throw new ApiError(400, "invalid_request", "brainstorm sessions span projects: whether they may reach any host is the organisation's setting");
    if (patch.network?.egress) {
      const list = [...new Set(patch.network.egress.map((e) => e.trim().toLowerCase()))];
      if (project) this.#projectEgress = list;
      else this.#orgEgress = list;
    }
    if (project && patch.network?.mode) this.#mode = patch.network.mode;
    if (!project && patch.network?.brainstorm !== undefined) this.#brainstormAnywhere = patch.network.brainstorm;
    return this.#settings(project);
  }
  override organizationSettings(): Promise<SettingsResponse> {
    return Promise.resolve(this.#settings(false));
  }
  override async updateOrganizationSettings(patch: SettingsPatch): Promise<SettingsResponse> {
    await wait(80);
    return this.#patch(false, patch);
  }
  override projectSettings(_projectId?: string): Promise<SettingsResponse> {
    return Promise.resolve(this.#settings(true));
  }
  override async updateProjectSettings(_projectId: string, patch: SettingsPatch): Promise<SettingsResponse> {
    await wait(80);
    return this.#patch(true, patch);
  }
  override refusedNames(): Promise<{ refused: RefusedName[] }> {
    const reach = this.#settings(true).network.effective;
    return Promise.resolve({ refused: this.#refused.filter((r) => !egressAllows(reach, r.name)) });
  }
  override async allowNames(_projectId: string, names: string[]): Promise<SettingsResponse> {
    await wait(80);
    return this.#patch(true, { network: { egress: [...this.#projectEgress, ...names] } });
  }
  override projectOverview() {
    return Promise.resolve({ project: { id: PROJECT.id, name: PROJECT.name }, epics: [{ id: EPIC.id, title: EPIC.title, description: "", position: 0, state: "active" as const, stateSet: false, tasks: 6, lanes: { done: 1, review: 1, progress: 2, backlog: 2 }, prs: { ci_running: 1 }, owners: [], costUsd: 8.4, machineUsd: 0.4, lastActivity: new Date().toISOString(), needsYou: 1, ...(this.#peers ? { waiting: [["WC-214", "WC-212"] as [string, string]] } : {}), createdAt: new Date().toISOString(), updatedAt: new Date().toISOString() }] });
  }
  override pushKey(): Promise<{ publicKey: string }> {
    return Promise.reject(new ApiError(404, "not_found", "No push in the fixtures."));
  }
  override subscribePush(_subscription: PushSubscriptionJSON): Promise<{ subscribed: boolean }> {
    return Promise.resolve({ subscribed: false });
  }
  override machineSizes() {
    return Promise.resolve({ sizes: MACHINE_SIZES, canEdit: true });
  }
  // The image library is empty in the fixtures: the real backend's browser
  // tests show it full. Builds are off (no dude layer), as on a dude without one.
  override imageChoices(): ReturnType<ApiClient["imageChoices"]> {
    return Promise.resolve({ images: [], defaultImageId: null });
  }
  override images() {
    return Promise.resolve({ images: [], queue: [], defaultImageId: null, builder: { available: false, layer: null, cpus: 1.5, memoryMiB: 1536, lastSeenAt: null, offline: false }, canEdit: true });
  }
  override machinePools(): ReturnType<ApiClient["machinePools"]> {
    return Promise.resolve({ pools: [], readAt: new Date().toISOString(), problem: "no lux in the fixtures" });
  }
  // Images may be attached, within the domain's limits, as on a dude with photo storage.
  override attachmentLimits(): Promise<AttachmentLimits> {
    return Promise.resolve({ enabled: true, types: [...ATTACHMENT_TYPES], ...ATTACHMENT_LIMITS });
  }
  override modelTiers(): ReturnType<ApiClient["modelTiers"]> {
    return Promise.resolve({ tiers: MODEL_TIERS, canEdit: true, upgrade: [] });
  }
  override proxyModels() {
    return Promise.resolve({ models: ["claude-opus-5-5", "claude-fable-5-1", "gpt-5.6-sol"], source: "llm.example/v1", problem: null });
  }

  // -- judgements: Off, and nothing asked yet --------------------------------

  #judgementTier: string | null = null;
  override judgementSettings(): ReturnType<ApiClient["judgementSettings"]> {
    return Promise.resolve({ tierId: this.#judgementTier, canEdit: true });
  }
  override setJudgementTier(tierId: string | null): ReturnType<ApiClient["setJudgementTier"]> {
    this.#judgementTier = tierId;
    return this.judgementSettings();
  }
  override judgements(): ReturnType<ApiClient["judgements"]> {
    return Promise.resolve({ calls: [], summary: { calls: 0, since: new Date(Date.now() - 7 * 86_400_000).toISOString() }, askers: [], next: null });
  }

  // -- chat: Slack installed, you connected, a few requests -------------------

  #chatInstructions = "#support is almost always about Billing (BIL).\nBugs about exports go to the Exports epic.";
  #slackInstructions = "#eng-* channels belong to engineering: prefer a task over a brainstorm there.";
  #slackInstalled = true;
  #slackLinked = true;
  override chatOverview(): ReturnType<ApiClient["chatOverview"]> {
    const you = PEOPLE[0]!;
    return Promise.resolve({
      providers: [{ provider: SLACK, installed: this.#slackInstalled, workspaceName: this.#slackInstalled ? "Acme" : null,
        workspaceDomain: this.#slackInstalled ? "acme-hq" : null, installedAt: this.#slackInstalled ? "2026-10-09T09:00:00Z" : null,
        connected: this.#slackInstalled && this.#slackLinked ? { handle: "marcio", displayName: you.name, linkedAt: "2026-10-09T09:05:00Z", mentions: 14 } : null }],
      canEdit: true, admins: [{ id: you.id, name: you.name, photoUrl: null, online: true }],
    });
  }
  override chatInstallation(): ReturnType<ApiClient["chatInstallation"]> {
    const you = { id: PEOPLE[0]!.id, name: PEOPLE[0]!.name, photoUrl: null, online: true };
    return Promise.resolve({ provider: SLACK, installed: this.#slackInstalled, canEdit: true, configured: true,
      workspaceName: this.#slackInstalled ? "Acme" : null, workspaceDomain: this.#slackInstalled ? "acme-hq" : null,
      installedAt: this.#slackInstalled ? "2026-10-09T09:00:00Z" : null, installedBy: this.#slackInstalled ? you : null,
      botUser: this.#slackInstalled ? "UB0DUDE" : null,
      scopes: [], connectedCount: this.#slackInstalled ? 7 : 0, connected: null, admins: [you],
      health: this.#slackInstalled ? { lastEventAt: new Date(Date.now() - 120_000).toISOString(), failedToday: 0, lastFailure: null } : null,
      people: this.#slackInstalled ? [{ person: you, handle: "marcio", displayName: you.name, linkedAt: "2026-10-09T09:05:00Z" }] : null });
  }
  override async installChat(): ReturnType<ApiClient["installChat"]> {
    this.#slackInstalled = true;
    return { url: "#/org/settings/chat/slack" };
  }
  override async disconnectChat(): Promise<void> {
    this.#slackInstalled = false;
  }
  override async connectChat(): ReturnType<ApiClient["connectChat"]> {
    this.#slackLinked = true;
    return { url: "#/me/settings" };
  }
  override async unlinkChat(): Promise<void> {
    this.#slackLinked = false;
  }
  override chatConnectState(): ReturnType<ApiClient["chatConnectState"]> {
    return Promise.resolve({ status: this.#slackLinked ? "connected" : "ready", provider: SLACK, workspaceName: "Acme", workspaceDomain: "acme-hq",
      connected: this.#slackLinked ? { handle: "marcio", displayName: PEOPLE[0]!.name } : null,
      asker: this.#slackLinked ? null : { id: "U1", handle: "marcio", displayName: PEOPLE[0]!.name } });
  }
  override routingInstructions(): ReturnType<ApiClient["routingInstructions"]> {
    return Promise.resolve({ builtIn: CHAT_BUILT_IN, additional: this.#chatInstructions, canEdit: true });
  }
  override async setRoutingInstructions(additional: string): ReturnType<ApiClient["setRoutingInstructions"]> {
    this.#chatInstructions = additional;
    return this.routingInstructions();
  }
  override providerRoutingInstructions(): ReturnType<ApiClient["providerRoutingInstructions"]> {
    return Promise.resolve({ builtIn: CHAT_BUILT_IN, organisation: this.#chatInstructions, additional: this.#slackInstructions,
      installed: this.#slackInstalled, canEdit: true });
  }
  override async setProviderRoutingInstructions(_provider: string, additional: string): ReturnType<ApiClient["setProviderRoutingInstructions"]> {
    this.#slackInstructions = additional;
    return this.providerRoutingInstructions();
  }
  #chatProjects = [{ id: "prj_bil", key: "BIL", name: "Billing" }, { id: "prj_abs", key: "ABS", name: "Acme Backend" },
    { id: "prj_sec", key: "SEC", name: "Security" }];
  #channelProjects: Record<string, { name: string; ids: string[] }> = { C1: { name: "#support", ids: ["prj_bil"] },
    C2: { name: "#nightly", ids: [] } };
  #hiddenProjects: string[] = [];
  override chatProjects(): ReturnType<ApiClient["chatProjects"]> {
    const refs = (ids: string[]) => this.#chatProjects.filter((p) => ids.includes(p.id));
    return Promise.resolve({
      channels: Object.entries(this.#channelProjects).map(([id, c]) => ({ conversationId: id, conversationName: c.name, projects: refs(c.ids) })),
      hidden: refs(this.#hiddenProjects), projects: [...this.#chatProjects], canEdit: true,
    });
  }
  override async setChannelProjects(_provider: string, conversationId: string, conversationName: string, projectIds: string[]):
    ReturnType<ApiClient["setChannelProjects"]> {
    this.#channelProjects[conversationId] = { name: conversationName, ids: [...projectIds] };
    return this.chatProjects();
  }
  override async setHiddenProjects(_provider: string, projectIds: string[]): ReturnType<ApiClient["setHiddenProjects"]> {
    this.#hiddenProjects = [...projectIds];
    return this.chatProjects();
  }
  override chatRequests(filter: Parameters<ApiClient["chatRequests"]>[0] = {}): ReturnType<ApiClient["chatRequests"]> {
    const p = (i: number) => ({ id: PEOPLE[i % PEOPLE.length]!.id, name: PEOPLE[i % PEOPLE.length]!.name, photoUrl: null, online: i === 0 });
    const ago = (m: number) => new Date(Date.now() - m * 60_000).toISOString();
    const rows: ChatRequestRow[] = [
      { id: "chr_1", provider: "slack", conversationKind: "public", conversationName: "#eng-exports", externalUserName: p(1).name, person: p(1),
        text: "open an epic in billing so CSV exports stop timing out, with the tasks it needs", permalink: "", route: "epic", askedRoute: null,
        confidence: 0.86, reasoning: "Several pieces of work in BIL.", rounds: 0, result: { kind: "epic", id: "epc_csv", label: "BIL › CSV exports" }, failure: null, madeRoute: null,
        sharedAdded: [], sharedSkipped: [], linked: [], createdAt: ago(8) },
      { id: "chr_2", provider: "slack", conversationKind: "private", conversationName: "#design-private", externalUserName: p(0).name, person: p(0),
        text: "let's think through the export settings screen together", permalink: "", route: "brainstorm", askedRoute: null, confidence: 0.79,
        reasoning: "A discussion.", rounds: 0, result: { kind: "session", id: "ssn_9d2p", label: "Export settings screen" }, failure: null, madeRoute: null,
        sharedAdded: [p(1), p(2)], sharedSkipped: ["U9", "U8"], linked: [], createdAt: ago(16) },
      { id: "chr_3", provider: "slack", conversationKind: "public", conversationName: "#eng-exports", externalUserName: p(1).name, person: p(1),
        text: "hmm thoughts?", permalink: "", route: "brainstorm", askedRoute: "task", confidence: 0.41,
        reasoning: "Might be a task; under the 75% bar.", rounds: 2, result: { kind: "session", id: "ssn_4hq1", label: "Nightly failures" }, failure: null, madeRoute: null, sharedAdded: [], sharedSkipped: [],
        linked: [{ key: "BIL", name: "Billing", by: p(1).name }], createdAt: ago(180) },
      { id: "chr_4", provider: "slack", conversationKind: "public", conversationName: "#support", externalUserName: "Jon Kowalski", person: null,
        text: "@dude summarise this thread into a bug", permalink: "", route: "not_connected", askedRoute: null, confidence: null,
        reasoning: "Their account is not connected.", rounds: 0, result: null, failure: null, madeRoute: null, sharedAdded: [], sharedSkipped: [], linked: [], createdAt: ago(420) },
    ];
    const matched = rows.filter((r) => (!filter.provider || r.provider === filter.provider) && (!filter.route || r.route === filter.route));
    const week = matched.filter((r) => Date.parse(r.createdAt) > Date.now() - 7 * 86_400_000);
    return Promise.resolve({
      requests: filter.limit ? matched.slice(0, filter.limit) : matched,
      ...(filter.summary ? { week: { mentions: week.length, asked: week.filter((r) => r.confidence !== null && r.route !== "task_link").length } } : {}),
    });
  }

  // -- servers --------------------------------------------------------------

  override projectServers(): Promise<{ servers: Recipe[]; previews: PreviewSettings }> {
    return Promise.resolve({ servers: [...this.#recipes], previews: this.#previews });
  }
  override async putProjectServer(_projectId: string, name: string, recipe: RecipeInput): Promise<Recipe> {
    await wait(150);
    if (recipe.name !== name && this.#recipes.some((r) => r.name === recipe.name)) throw new ApiError(409, "name_taken", `There is already a server called ${recipe.name}.`);
    const saved: Recipe = { ...recipe, updatedAt: new Date().toISOString(), updatedBy: { id: YOU, name: PEOPLE[0]!.name } };
    const at = this.#recipes.findIndex((r) => r.name === name);
    if (at >= 0) this.#recipes[at] = saved;
    else this.#recipes.push(saved);
    return saved;
  }
  override async removeProjectServer(_projectId: string, name: string): Promise<void> {
    await wait(100);
    this.#recipes = this.#recipes.filter((r) => r.name !== name);
  }
  override async updatePreviewSettings(_projectId: string, settings: PreviewSettings): Promise<PreviewSettings> {
    await wait(100);
    const refused = settings.egress.map(egressProblem).find((p) => p !== null);
    if (refused) throw new ApiError(400, "invalid_request", `egress: ${refused}`);
    this.#previews = { ...this.#previews, ...settings };
    return this.#previews;
  }
  override projectSecrets(): Promise<{ secrets: ProjectSecret[] }> {
    return Promise.resolve({ secrets: [...this.#secrets] });
  }
  override async addProjectSecret(_projectId: string, name: string, value: string, recipients?: readonly SecretRecipient[]): Promise<ProjectSecret> {
    await wait(120);
    const problem = secretNameProblem(name, { secrets: this.#secrets.map((s) => s.name), recipes: this.#recipes });
    if (problem) throw new ApiError(problem.kind === "conflict" ? 409 : 400, problem.kind, problem.message);
    const saved: ProjectSecret = { name, recipients: recipients ? [...recipients] : [...DEFAULT_SECRET_RECIPIENTS], hint: secretHint(value), updatedAt: new Date().toISOString(), updatedBy: { id: YOU, name: PEOPLE[0]!.name } };
    this.#secrets = [...this.#secrets, saved].sort((a, b) => a.name.localeCompare(b.name));
    return saved;
  }
  override async changeProjectSecretRecipients(_projectId: string, name: string, recipients: readonly SecretRecipient[]): Promise<ProjectSecret> {
    await wait(120);
    const at = this.#secrets.findIndex((s) => s.name === name);
    if (at < 0) throw new ApiError(404, "not_found", `no secret ${name}`);
    if (recipients.length === 0) throw new ApiError(400, "invalid_request", SECRET_RECIPIENTS_REQUIRED);
    const saved: ProjectSecret = { ...this.#secrets[at]!, recipients: [...recipients], updatedAt: new Date().toISOString(), updatedBy: { id: YOU, name: PEOPLE[0]!.name } };
    this.#secrets[at] = saved;
    return saved;
  }
  override async replaceProjectSecret(_projectId: string, name: string, value: string): Promise<ProjectSecret> {
    await wait(120);
    const at = this.#secrets.findIndex((s) => s.name === name);
    if (at < 0) throw new ApiError(404, "not_found", `no secret ${name}`);
    const saved: ProjectSecret = { name, recipients: this.#secrets[at]!.recipients, hint: secretHint(value), updatedAt: new Date().toISOString(), updatedBy: { id: YOU, name: PEOPLE[0]!.name } };
    this.#secrets[at] = saved;
    return saved;
  }
  override async removeProjectSecret(_projectId: string, name: string): Promise<void> {
    await wait(100);
    this.#secrets = this.#secrets.filter((s) => s.name !== name);
  }
  override taskServers(): Promise<TaskServers> {
    return Promise.resolve(this.#snapshot());
  }
  override runServers(): Promise<TaskServers> {
    return Promise.resolve(this.#snapshot());
  }
  /** What a read returns: copies, and the recipes as they are now. */
  #snapshot(): TaskServers {
    return { ...this.#servers, servers: this.#servers.servers.map((s) => ({ ...s })), recipes: [...this.#recipes] };
  }
  #find(name: string): RunServer {
    const s = this.#servers.servers.find((x) => x.name === name);
    if (!s) throw new ApiError(404, "not_found", `No server called ${name} on this run.`);
    return s;
  }
  #set(name: string, patch: Partial<RunServer>) {
    Object.assign(this.#find(name), patch, { since: new Date().toISOString() });
    this.#changed();
  }
  override async serverAction(_runId: string, name: string, action: "start" | "stop" | "restart"): Promise<RunServer> {
    await wait(120);
    const s = this.#find(name);
    if (!this.#servers.run) throw new ApiError(409, "not_running", "The run is not running.");
    if (action === "stop") {
      this.#set(name, { state: "stopped", stopReason: "stopped", stoppedEpoch: s.epoch });
      return s;
    }
    if (!s.command) throw new ApiError(409, "no_command", `${name} has no command; start it by hand in the container.`);
    // A fresh start forgets how the last one ended.
    delete s.exitCode;
    delete s.error;
    this.#set(name, { state: "starting" });
    // The port answers a moment later — unless it is api's in scenario c, where it never does.
    later(() => {
      const now = this.#servers.servers.find((x) => x.name === name);
      if (now?.state !== "starting") return;
      if (this.#scenario === "c" && name === "api") this.#set(name, { state: "exited", exitCode: 1, error: "listen tcp :8080: bind: address already in use" });
      else this.#set(name, { state: "ready", readySince: new Date().toISOString() });
    }, 1_800);
    if (this.#servers.moved && this.#servers.servers.every((x) => x.name === name || x.state !== "stopped")) this.#servers.moved = null;
    return s;
  }
  override async serversAll(_runId: string, action: "start-all" | "stop-all"): Promise<TaskServers> {
    for (const s of this.#servers.servers) {
      if (action === "start-all" && s.command && canStart(s)) await this.serverAction(_runId, s.name, "start");
      if (action === "stop-all" && canStop(s)) await this.serverAction(_runId, s.name, "stop");
    }
    if (action === "start-all") this.#servers.moved = null;
    return this.#snapshot();
  }
  override async addRunServer(_runId: string, input: AddServer): Promise<RunServer> {
    await wait(150);
    const recipe = "recipe" in input ? this.#recipes.find((r) => r.name === input.recipe) : null;
    if ("recipe" in input && !recipe) throw new ApiError(404, "not_found", `The project has no server called ${input.recipe}.`);
    const name = recipe ? recipe.name : (input as { name: string }).name;
    if (this.#servers.servers.some((s) => s.name === name)) throw new ApiError(409, "name_taken", `${name} is already on this run.`);
    const port = recipe ? recipe.port : (input as { port: number }).port;
    const given = recipe ? recipe.command : (input as { command?: string | string[] | null }).command;
    const command = Array.isArray(given) ? given : given ? ["sh", "-c", given] : null;
    const suffix = this.#servers.run?.luxRunId.replace(/^run_/, "") ?? RUN_SUFFIX;
    const added = server(name, port, {
      state: "stopped",
      command,
      workdir: recipe?.workdir ?? (input as { workdir?: string }).workdir ?? "",
      since: new Date().toISOString(),
    }, suffix);
    this.#servers.servers.push(added);
    this.#logs[name] = [];
    this.#changed();
    if (command) await this.serverAction(_runId, name, "start");
    return added;
  }
  override async removeRunServer(_runId: string, name: string): Promise<void> {
    await wait(100);
    this.#find(name);
    this.#servers.servers = this.#servers.servers.filter((s) => s.name !== name);
    this.#changed();
  }
  override serverLog(_runId: string, name: string): Promise<{ lines: ServerLogLine[] }> {
    return Promise.resolve({ lines: this.#logs[name] ?? [] });
  }
  override async startPreview(): Promise<TaskServers> {
    await wait(200);
    if (this.#servers.run) throw new ApiError(409, "preview_running", "A run is already serving this task.");
    const run = { ...previewRun, id: "run_preview_1", startedAt: new Date().toISOString(), previewStage: "scheduling" as const };
    const suffix = run.luxRunId.replace(/^run_/, "");
    this.#servers = {
      run,
      servers: this.#recipes.map((r) => server(r.name, r.port, { state: "stopped", fromSpec: r.autostartInPreviews, since: new Date().toISOString() }, suffix)),
      moved: null,
      recipes: [...this.#recipes],
      preview: null,
    };
    this.#task = { ...this.#task, status: "running" };
    this.#changed();
    // The stages, one after another, then the autostart servers come up.
    const stages = ["cloning", "setup", "starting", "ready"] as const;
    stages.forEach((stage, i) => later(() => {
      if (this.#servers.run?.id !== run.id) return;
      this.#servers.run = { ...this.#servers.run, previewStage: stage, luxState: stage === "ready" ? "running" : "starting" };
      if (stage === "starting") for (const s of this.#servers.servers) if (s.fromSpec) Object.assign(s, { state: "starting", since: new Date().toISOString() });
      if (stage === "ready") for (const s of this.#servers.servers) if (s.fromSpec) Object.assign(s, { state: "ready", readySince: new Date().toISOString(), since: new Date().toISOString() });
      this.#changed();
    }, 2_500 * (i + 1)));
    return this.#snapshot();
  }
  override async stopPreview(): Promise<TaskServers> {
    await wait(150);
    if (this.#servers.run?.kind !== "preview") throw new ApiError(404, "not_found", "No branch preview is live.");
    this.#servers = { ...this.#servers, run: null, servers: [], moved: null };
    this.#task = { ...this.#task, status: "review" };
    this.#changed();
    return this.#snapshot();
  }

  // -- writes the screens can reach that change nothing here -----------------

  override setWhere(): void {}
  override reassignTask(): Promise<never> {
    return Promise.reject(new ApiError(400, "fixtures", "Not in the fixtures."));
  }
  /**
   * A steer plays as lux now reports one: taken at once while the agent's
   * command runs, then read at its next step — the command finishes, the
   * delivery lands, the agent's next call follows.
   */
  override async steer(runId: string, text: string, options: { interrupt?: boolean; supersedes?: string } = {}) {
    await wait(150);
    const id = `dir_fx_${++streamCursor}`;
    const record = (eventType: string, payload: Record<string, unknown>, actor: PersistedEvent["actor"] = { type: "system", id: "dude" }) => {
      const cursor = ++streamCursor;
      const e = {
        eventId: `evt_fx_${cursor}`, cursor, eventType, occurredAt: new Date().toISOString(), organizationId: ORG.id,
        projectId: PROJECT.id, taskId: TASK_ID, runId, sessionId: `${runId}-s`, workflowRunId: null, actor,
        source: "orchestrator", correlationId: null, causationId: null, payload,
      } as unknown as PersistedEvent;
      this.#events.push(e);
      emit(e);
    };
    record("run.steered", { directiveId: id, text, scope: "run", interrupt: options.interrupt === true, supersedes: options.supersedes ?? null },
      { type: "person", id: YOU });
    later(() => record("run.directive.accepted", { directiveId: id, lands: "next_step", receipt: true }), 400);
    const open = [...this.#events].reverse().find((e) => e.eventType === "agent.tool.called");
    const done = open && !this.#events.some((e) => e.eventType === "agent.tool.completed" && e.payload?.callId === open.payload?.callId);
    later(() => {
      if (done) record("agent.tool.completed", { tool: open!.payload?.tool, callId: open!.payload?.callId, status: "completed", exitCode: 0 },
        { type: "agent", id: "implementer" });
      record("run.directive.delivered", { directiveId: id, read: true });
      record("agent.tool.called", { tool: "read", callId: `c_fx_${streamCursor}`, input: { file_path: "apps/web/src/checkout/PaymentStep.tsx" } },
        { type: "agent", id: "implementer" });
    }, options.interrupt ? 600 : 6000);
    return { id } as unknown as Awaited<ReturnType<ApiClient["steer"]>>;
  }
  override pause(): Promise<never> {
    return Promise.reject(new ApiError(400, "fixtures", "Not in the fixtures."));
  }
  override abort(_runId?: string, _reason?: string): ReturnType<ApiClient["abort"]> {
    return Promise.reject(new ApiError(400, "fixtures", "Not in the fixtures."));
  }
  override runDiff(runId: string): ReturnType<ApiClient["runDiff"]> {
    const state = localStorage.getItem("dude.fixtures.checkout");
    if (state === "error") return Promise.reject(new ApiError(503, "unavailable", "Fixture checkout could not be read."));
    const snapshot = snapshots(this.#currentAttempt()).tbs_fx_web!;
    return Promise.resolve({ base: snapshot.mergeBaseSha, files: state === "empty" ? [] : snapshot.files.slice(0, 2),
      checksum: `checkout-${runId}-${state ?? "populated"}`, final: false, updatedAt: new Date().toISOString() });
  }

  // -- automations ------------------------------------------------------------
  #automations = new FixtureAutomations();
  #auto<T>(f: () => T): Promise<T> {
    try {
      return Promise.resolve(f());
    } catch (e) {
      return Promise.reject(new ApiError(404, "not_found", e instanceof Error ? e.message : String(e)));
    }
  }
  override automations(query: Record<string, string> = {}): ReturnType<ApiClient["automations"]> {
    return this.#auto(() => this.#automations.all(query));
  }
  override projectAutomations(projectId: string): ReturnType<ApiClient["projectAutomations"]> {
    return this.#auto(() => this.#automations.project(projectId));
  }
  override automation(id: string): ReturnType<ApiClient["automation"]> {
    return this.#auto(() => this.#automations.one(id));
  }
  override createAutomation(input: Parameters<ApiClient["createAutomation"]>[0]): ReturnType<ApiClient["createAutomation"]> {
    return this.#auto(() => this.#automations.create(input));
  }
  override updateAutomation(id: string, input: Parameters<ApiClient["updateAutomation"]>[1]): ReturnType<ApiClient["updateAutomation"]> {
    return this.#auto(() => this.#automations.update(id, input));
  }
  override deleteAutomation(id: string): Promise<void> {
    return this.#auto(() => this.#automations.remove(id));
  }
  override setAutomationEnabled(id: string, enabled: boolean): ReturnType<ApiClient["setAutomationEnabled"]> {
    return this.#auto(() => this.#automations.enable(id, enabled));
  }
  override transferAutomation(id: string, personId: string): ReturnType<ApiClient["transferAutomation"]> {
    return this.#auto(() => this.#automations.transfer(id, personId));
  }
  override automationRepositories(): ReturnType<ApiClient["automationRepositories"]> {
    return this.#auto(() => this.#automations.repositories());
  }
  override scheduleNext(cron: string, tz: string): ReturnType<ApiClient["scheduleNext"]> {
    return this.#auto(() => this.#automations.scheduleNext(cron, tz));
  }
  override eventSubscriptions(): ReturnType<ApiClient["eventSubscriptions"]> {
    return this.#auto(() => this.#automations.subscriptions());
  }
  override automationRuns(id: string): ReturnType<ApiClient["automationRuns"]> {
    return this.#auto(() => this.#automations.runsOf(id));
  }
  override automationRun(id: string, runId: string): ReturnType<ApiClient["automationRun"]> {
    return this.#auto(() => this.#automations.run(id, runId));
  }
  override automationDeliveries(): ReturnType<ApiClient["automationDeliveries"]> {
    return this.#auto(() => this.#automations.deliveries());
  }
  override automationDeliveryList(id: string, verdict?: DeliveryFilter): ReturnType<ApiClient["automationDeliveryList"]> {
    return this.#auto(() => this.#automations.deliveryList(id, verdict));
  }
  override automationDelivery(id: string, deliveryId: string): ReturnType<ApiClient["automationDelivery"]> {
    return this.#auto(() => this.#automations.delivery(id, deliveryId));
  }
  override rotateIncomingSecret(id: string): ReturnType<ApiClient["rotateIncomingSecret"]> {
    return this.#auto(() => this.#automations.rotate(id));
  }
  override evaluateIncoming(id: string, body: Record<string, unknown>): ReturnType<ApiClient["evaluateIncoming"]> {
    return this.#auto(() => this.#automations.evaluateIncoming(id, body));
  }
  override runAutomation(id: string, body: Parameters<ApiClient["runAutomation"]>[1]): ReturnType<ApiClient["runAutomation"]> {
    return this.#auto(() => this.#automations.runNow(id, body));
  }
  override evaluateTestEvent(id: string, body: Record<string, unknown>): ReturnType<ApiClient["evaluateTestEvent"]> {
    return this.#auto(() => this.#automations.evaluate(id, body));
  }
  override startAutomationFresh(): Promise<void> {
    return Promise.resolve();
  }
  override automationPromptHistory(id: string): ReturnType<ApiClient["automationPromptHistory"]> {
    return this.#auto(() => this.#automations.promptHistory(id));
  }
  override restoreAutomationPrompt(id: string, versionId: string): ReturnType<ApiClient["restoreAutomationPrompt"]> {
    return this.#auto(() => this.#automations.restorePrompt(id, versionId));
  }
  override duplicateAutomation(id: string): ReturnType<ApiClient["duplicateAutomation"]> {
    return this.#auto(() => this.#automations.duplicate(id));
  }
  /** An automation as the fixture backend holds it now, read synchronously (tests). */
  fixtureAutomation(id: string) {
    return this.#automations.one(id);
  }
  // -- the organisation's secrets (fixtures/orgSecrets.ts) --
  #orgSecrets = new FixtureOrgSecrets();
  override async organizationSecrets(_orgId: string): ReturnType<ApiClient["organizationSecrets"]> {
    return this.#orgSecrets.read(ORG, this.#secrets.map((s) => s.name), this.#automations.list);
  }
  override async addOrganizationSecret(_orgId: string, name: string, value: string, recipients: readonly SecretRecipient[]): ReturnType<ApiClient["addOrganizationSecret"]> {
    await wait(120);
    return this.#orgSecrets.add(name, value, recipients);
  }
  override async changeOrganizationSecretRecipients(_orgId: string, name: string, recipients: readonly SecretRecipient[]): ReturnType<ApiClient["changeOrganizationSecretRecipients"]> {
    await wait(120);
    return this.#orgSecrets.recipients(name, recipients);
  }
  override async replaceOrganizationSecret(_orgId: string, name: string, value: string): ReturnType<ApiClient["replaceOrganizationSecret"]> {
    await wait(120);
    return this.#orgSecrets.replace(name, value);
  }
  override async removeOrganizationSecret(_orgId: string, name: string): Promise<void> {
    await wait(100);
    this.#orgSecrets.remove(name);
  }
  // Organisation settings reads these on every page: answered here so the fixtures never reach a control plane.
  override memoryIndex(): ReturnType<ApiClient["memoryIndex"]> {
    return Promise.resolve({ health: {}, total: 0, waiting: 0, failed: 0, kinds: [], failures: [] });
  }
  override invitationCounts(): ReturnType<ApiClient["invitationCounts"]> {
    return Promise.resolve({ pending: 0, expired: 0, accepted: 0, revoked: 0, all: 0 });
  }
}
