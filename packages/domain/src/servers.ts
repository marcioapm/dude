import { z } from "zod";

/**
 * Servers: what a Run can serve, through lux. A project defines its
 * servers (recipes); a person adds them to a task's Run, and a branch
 * preview starts those marked to start in previews. Shared by the API and
 * the web app; the orchestrator answers with the same shapes
 * (orchestrator/internal/servers).
 */

/**
 * A server's name, as lux takes it: part of its URL
 * (`<name>-<run>.<domain>`), so a DNS label's start, at most 30, never
 * ending in '-'.
 */
export const SERVER_NAME = /^[a-z][a-z0-9-]{0,29}$/;

export const serverNameSchema = z
  .string()
  .regex(SERVER_NAME, "lowercase letters, digits and '-', starting with a letter, at most 30")
  .refine((n) => !n.endsWith("-"), "must not end in '-'");

export const serverPortSchema = z.number().int().min(1).max(65535);

/** Inside the checkout: relative, never climbing out of it. '' is its root. */
export const serverWorkdirSchema = z
  .string()
  .max(500)
  .refine((w) => !w.startsWith("/") && !w.split("/").includes(".."), "relative to the repository, inside it");

/** An environment variable's name, as lux takes one. */
export const ENV_NAME = /^[A-Za-z_][A-Za-z0-9_]*$/;

// LUX_ is lux's own prefix, refused in any letter case.
export const envNameSchema = z.string().regex(ENV_NAME, "an environment variable's name")
  .refine((n) => !/^lux_/i.test(n), "the LUX_ prefix is reserved");

/** A recipe as a maintainer writes it (`PUT /v1/projects/:id/servers/:name`). */
export const recipeInputSchema = z.object({
  name: serverNameSchema,
  port: serverPortSchema,
  command: z.string().trim().min(1).max(4000),
  workdir: serverWorkdirSchema.default(""),
  setup: z.string().max(4000).nullable().default(null),
  env: z
    .array(z.object({ name: envNameSchema, value: z.string().max(4000) }))
    .max(100)
    .default([])
    .refine((env) => new Set(env.map((e) => e.name)).size === env.length, "each variable once"),
  autostartInPreviews: z.boolean().default(false),
});
export type RecipeInput = z.infer<typeof recipeInputSchema>;

/** A project's server, as the API shows it. */
export interface Recipe extends RecipeInput {
  updatedAt: string;
  updatedBy: { id: string; name: string } | null;
}

/** A concrete hostname: labels of letters, digits, '-' and '_'. */
const HOSTNAME = /^[a-z0-9_]([a-z0-9_-]{0,61}[a-z0-9_])?(\.[a-z0-9_]([a-z0-9_-]{0,61}[a-z0-9_])?)*\.?$/i;
/** What follows a wildcard's "*.", as lux takes it (lux#68): at least two labels. */
const WILDCARD_DOMAIN = /^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$/i;
const IPV4 = /^(25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)(\.(25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)){3}$/;

function isIPv6(s: string): boolean {
  if (!/^[0-9a-f:.]+$/i.test(s) || !s.includes(":")) return false;
  try {
    new URL(`http://[${s}]/`);
    return true;
  } catch {
    return false;
  }
}

const validWildcard = (e: string) => e.startsWith("*.") && e.length <= 255 && WILDCARD_DOMAIN.test(e.slice(2));

/**
 * Why lux would refuse an egress entry, or null if it takes it: "*"
 * (anywhere), an address, a CIDR range, a concrete hostname, or a wildcard
 * `*.example.com` — every name under the domain, not the domain itself.
 * A refused wildcard is said in lux's own words. Mirrored by the
 * orchestrator's lux.ParseEgressRule.
 */
export function egressProblem(entry: string): string | null {
  const e = entry.trim();
  if (e === "*" || IPV4.test(e) || isIPv6(e)) return null;
  if (e.includes("*")) {
    if (validWildcard(e)) return null;
    const cut = e.search(/[:/]/);
    return cut > 0 && validWildcard(e.slice(0, cut))
      ? `${e}: a wildcard is a domain only, without a port or path`
      : `${e}: a wildcard is "*." then a domain of at least two labels, e.g. *.example.com`;
  }
  if (e.includes("/")) {
    const [ip, bits, ...rest] = e.split("/");
    const max = IPV4.test(ip!) ? 32 : isIPv6(ip!) ? 128 : -1;
    if (rest.length === 0 && max > 0 && /^\d{1,3}$/.test(bits!) && Number(bits) <= max) return null;
    return `${e}: not a CIDR range (an address, '/', and a prefix length up to ${max > 0 ? max : 32})`;
  }
  if (e.length > 253 || !HOSTNAME.test(e)) return `${e}: not a hostname, address or CIDR range`;
  return null;
}

/** An egress list as lux takes it: each entry valid, at most 200. */
const egressEntries = z
  .array(z.string().trim().min(1).max(255).superRefine((e, ctx) => {
    const problem = egressProblem(e);
    if (problem) ctx.addIssue({ code: z.ZodIssueCode.custom, message: problem });
  }))
  .max(200);

/** An agent egress list as stored: lowercased, each entry once. */
export const agentEgressSchema = egressEntries.transform((list) => [...new Set(list.map((e) => e.toLowerCase()))]);

/**
 * Whether a list lets a Run look a name up, as lux decides: "*", the name
 * itself, or a wildcard over a domain the name is under (never the domain
 * itself). Addresses and ranges admit no name. Mirrors lux's HostMatches.
 */
export function egressAllows(list: readonly string[], name: string): boolean {
  const n = name.toLowerCase().replace(/\.$/, "");
  return list.some((e) => {
    const rule = e.toLowerCase();
    return rule === "*" || rule === n || (validWildcard(rule) && n.endsWith(rule.slice(1)) && n.length > rule.length - 1);
  });
}

// A preview's wake timeouts; migration 114's preview_settings() fills the same defaults.
export const PREVIEW_FIRST_WAKE_TIMEOUT_DEFAULT_MINUTES = 15;
export const PREVIEW_WAKE_TIMEOUT_DEFAULT_MINUTES = 5;
export const PREVIEW_WAKE_TIMEOUT_MAX_MINUTES = 120;

/** How a project's branch previews run (`PUT /v1/projects/:id/preview-settings`). */
export const previewSettingsSchema = z.object({
  /**
   * An image typed by hand before the image library; kept only as stored:
   * the API takes it as null (clear) or unchanged. imageId wins over it.
   */
  image: z.string().trim().min(1).max(500).nullable().default(null),
  /** The library image previews run in; null: the project's runtime image. */
  imageId: z.string().min(1).max(100).nullable().default(null),
  /** Hosts (or addresses, CIDR ranges, wildcards) a preview may reach; "*" for anywhere. */
  egress: egressEntries.default([]),
  idleTimeoutMinutes: z.number().int().min(1).max(7 * 24 * 60).default(15),
  /**
   * How long lux's waking page waits for a preview before it says "no
   * answer", until the preview has served once (its first start may build
   * everything). lux takes up to 24 hours; dude bounds it to 2.
   */
  firstWakeTimeoutMinutes: z.number().int().min(1).max(PREVIEW_WAKE_TIMEOUT_MAX_MINUTES).default(PREVIEW_FIRST_WAKE_TIMEOUT_DEFAULT_MINUTES),
  /** The same for every wake after it has served once (a resume from its snapshot). */
  wakeTimeoutMinutes: z.number().int().min(1).max(PREVIEW_WAKE_TIMEOUT_MAX_MINUTES).default(PREVIEW_WAKE_TIMEOUT_DEFAULT_MINUTES),
  /** The machine size a preview runs on (an organization's size id); null: the organization's default size. */
  machineSize: z.string().min(1).max(100).nullable().default(null),
  /**
   * Automatic task previews (projects.auto_task_preview): when a task's pull request opens (dude opens it, or takes
   * over a person's) or reopens, dude prepares the task's preview, asleep until someone opens it. A task may say otherwise.
   */
  autoTaskPreview: z.boolean().default(false),
  /** Whether new Lux Runs of nested previews use disposable engine storage. Omission on PUT keeps the stored choice. */
  disposableEngineStore: z.boolean().optional(),
});
export type PreviewSettings = z.infer<typeof previewSettingsSchema> & { disposableEngineStore: boolean };
// The PUT body may omit disposableEngineStore (keep the stored choice); a read always carries it.
export type PreviewSettingsInput = z.infer<typeof previewSettingsSchema>;

export type ServerState = "stopped" | "starting" | "ready" | "unreachable" | "exited";

/**
 * Whether a preview server's pages load dude's commenting overlay. Not
 * available names what is missing: dude's origin (`auth.public_url`), or a
 * lux whose servers take inject (v0.1.32 or later).
 */
export const commentingSchema = z.discriminatedUnion("available", [
  z.object({ available: z.literal(true) }).strict(),
  z.object({ available: z.literal(false), reason: z.enum(["public_url", "lux"]) }).strict(),
]);
export type Commenting = z.infer<typeof commentingSchema>;

/** What a wakeable preview's server says about commenting: on every one of them, absent on any other server. */
export const serverCommentingSchema = z.object({
  commenting: commentingSchema,
  /**
   * Its Run is up and its pages are served without the overlay wanted now
   * (made before commenting, or for another origin). Restart it
   * (`POST /v1/runs/:id/servers/:name/restart`) to load it; an asleep
   * server gets it at its next wake and is never flagged.
   */
  needsRestart: z.boolean(),
});
export type ServerCommenting = z.infer<typeof serverCommentingSchema>;

/** One of a Run's servers, as lux reports it, passed through. */
export interface RunServer {
  name: string;
  port: number;
  command: string[] | null;
  workdir: string;
  env: Record<string, string>;
  fromSpec: boolean;
  state: ServerState;
  exitCode?: number;
  error?: string;
  since: string;
  readySince: string | null;
  stopReason: "stopped" | "run stopped" | "migrated" | "host lost" | null;
  stoppedEpoch: number | null;
  epoch: number;
  url: string | null;
  lastRequestAt?: string | null;
  /**
   * A wakeable preview's server (lux's own resource): lux's server state,
   * beside `state`, its process's. Absent on a Run's own servers.
   */
  serverState?: WakeableServerState;
  /** A wakeable preview's server: whether its pages load the commenting overlay (ServerCommenting). */
  commenting?: Commenting;
  needsRestart?: boolean;
}

/** lux's state of a server that wakes on request (`/v1/servers`' `state`). */
export type WakeableServerState = "ready" | "waking" | "asleep" | "stopped" | "unreachable" | "exited" | "no answer";

export type PreviewStage = "scheduling" | "image" | "volumes" | "cloning" | "container" | "setup" | "starting" | "ready" | "stopping";

/** lux's reason for a Run waiting because no host in its pool can run containers. */
export function waitsForContainerHost(reason: string | null | undefined): boolean {
  return Boolean(reason && /does not support nested containers|do not support nested containers/.test(reason));
}

/** A task's (or a Run's) servers: `GET /v1/tasks/:id/servers`, `GET /v1/runs/:id/servers`. */
export interface TaskServers {
  run: null | {
    id: string;
    luxRunId: string;
    kind: "agent" | "preview";
    label: string;
    /** dude's status for the Run, and lux's state. */
    state: string;
    luxState: string;
    host: string | null;
    startedAt: string | null;
    startedBy: { id: string; name: string } | null;
    branch: string | null;
    commit: string | null;
    previewStage: PreviewStage | null;
    previewStageSince?: string | null;
    parksAfterMinutes: number | null;
    terminalUrl: string | null;
    /** A preview whose servers wake on request: opening a URL starts it. */
    wakeable?: boolean;
    /** A wakeable preview nothing serves and no wake is due. */
    asleep?: boolean;
    /**
     * A wakeable preview's last failure: its Run failed to start (and
     * whether a new one is on its way), or stopped on its own. null once a
     * start runs.
     */
    error?: string | null;
    /** The memory limit lux gave its container, in bytes, when lux reports one. */
    memoryLimit?: number | null;
    /**
     * Why lux has not placed it yet, as lux says it, while it waits for a
     * host ("waiting for capacity: 1 host in its pool does not support
     * nested containers"); null once it has one.
     */
    waitingReason?: string | null;
  };
  servers: RunServer[];
  moved: null | { at: string; fromHost: string | null; toHost: string | null };
  recipes: Recipe[];
  /**
   * The task's live branch preview, when the Run shown is its agent's (a
   * task's servers only): so it can still be stopped. null otherwise.
   */
  preview: null | { id: string; luxRunId: string; state: string };
}

/**
 * Feedback on one running server, counted for its row: a branch preview's
 * open / resolved; a task's submitted items on this server's origin, open
 * (open, delivered, resolved not yet published) / done (resolved, replied).
 * `authors` is how many people submitted any of it.
 */
export interface RunningServerFeedback {
  open: number;
  resolved: number;
  authors: number;
}

/** One server of a running Run, as the project's Servers page lists it. */
export interface RunningServer {
  name: string;
  port: number;
  url: string | null;
  state: ServerState;
  serverState?: WakeableServerState | null;
  since: string | null;
  readySince: string | null;
  commenting?: Commenting;
  feedback: RunningServerFeedback;
}

/** A live Run of a project with servers: `GET /v1/projects/:id/servers/running`. */
export interface RunningRun {
  id: string;
  kind: "task" | "preview";
  task: { id: string; key: string; title: string } | null;
  branch: string | null;
  state: string;
  startedAt: string | null;
  startedBy: { id: string; name: string } | null;
  servers: RunningServer[];
}

export interface ProjectRunningServers {
  runs: RunningRun[];
}

/** What a person adds to a Run: a recipe, or a server of their own. */
export const addServerSchema = z.union([
  z.object({ recipe: serverNameSchema }).strict(),
  z.object({
    name: serverNameSchema,
    port: serverPortSchema,
    /** A shell command line, or argv. */
    command: z.union([z.string().max(4000), z.array(z.string()).min(1)]).nullish(),
    workdir: serverWorkdirSchema.optional(),
    env: z.union([z.record(envNameSchema, z.string()), z.array(z.object({ name: envNameSchema, value: z.string() }))]).optional(),
  }).strict(),
]);
export type AddServer = z.infer<typeof addServerSchema>;

/** The payload of a `servers.changed` event. */
export interface ServersChanged {
  taskId: string;
  runId: string;
  change: string;
  server?: string;
  state?: ServerState;
  exitCode?: number;
  luxState?: string;
  error?: string;
}
