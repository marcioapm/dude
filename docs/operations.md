# Operations

What a deployment of dude needs: the release, the processes, their
configuration, and the order of an upgrade. Building a release is in the
[README](../README.md#releases).

## GitHub credentials

Before running tasks against GitHub, configure the organization’s token
with the permissions for the operations it should perform. See
[GitHub credentials and permissions](github.md) for fine-grained and classic
PAT checklists, workflow-file access, CI reruns, webhooks and troubleshooting.
A successful connection or clone does not prove push/workflow access.

## The release

A GitHub Release per `v*` tag holds:

| Asset | What it is |
| --- | --- |
| `dude_<version>_linux_arm64.tar.gz`, `…_amd64.tar.gz` | The binaries and their data, below |
| `SHA256SUMS` | `sha256sum` output over the tarballs |

Unpack the tarball into a prefix ([layout](../README.md#releases)).
`dude-migrate` carries its migrations inside itself; it reads no SQL from
disk.

### Release archive

At the archive's root, beside `bin/` and `share/`, `FEATURES` lists what
the release supports, one word per line. A deployment tool reads it from
the archive before it relies on anything an older release lacks: a release
without the file, or without the word, does not support the feature.

| Feature | What it promises |
| --- | --- |
| `validate` | `dude-orchestrator validate` and `dude-backend validate` exist ([Validating a configuration](#validating-a-configuration)). Check it first: an older `dude-orchestrator` ignores the argument and **starts the service**. |
| `image-builder` | `bin/dude-image-builder` exists, migration 068 creates the `dude_builder` role it connects as, and the `[images]` and `[builder]` settings are known ([design](design/images.md)). Run the builder only for a release that declares it. It exits non-zero at start unless `podman info` reports the `cpu` and `memory` cgroup controllers for its user, and writes a heartbeat every 30 s that the Images page reads. |
| `git-credentials` | Every push and sync dude asks of lux carries freshly minted git credentials (`credentials` on `POST /v1/runs/{id}/push` and `/sync`). A luxd from before that field refuses it (422), so upgrade lux before this release ([lux version for fresh git credentials](#lux-version-for-fresh-git-credentials)). |

A release holds no agent image. `DUDE_AGENT_IMAGE` is the operator's own:
any registry lux's runners can pull from, pinned by digest
(`registry.example/agents@sha256:…`). A project's own `runtimeImage`
overrides it for that project. [`images/runtime/Dockerfile`](../images/runtime/Dockerfile)
is a starting point; it needs the release's `dude` CLI, which
`scripts/runtime-image.sh` builds before a local `docker build`.
If the image runs containers (`agent.nested_containers`), its workload
user's subordinate ids (`/etc/subuid`, `/etc/subgid`) must lie within
0–65535, the ids a lux Run maps; `useradd`'s default `100000:65536` does
not. The runtime image gives `agent` `agent:1:999` and `agent:1001:64535`.
dude checks this for library images when they build, never for
`DUDE_AGENT_IMAGE`.

The release also holds the dude layer's build context under
`share/dude/layer/`. At start, `dude-image-builder` adds the release's
`bin/dude`, hashes the context, CLI bytes and `builder.platform`, builds and
pushes the layer to `<parent of builder.repository>/layer:<hash>`, and
records its digest in `image_layers`; the orchestrator and backend read the
current row from there. Only identical CLI bytes, context files and platform reuse
an existing layer. The CLI embeds the release version, so every normal release
changes the tag and lazily re-finishes published versions on first use. A rollback
makes its recorded layer current again without rebuilding it. `builder.platform`
defaults to `linux/runtime.GOARCH`; an explicit setting is preserved, but publishing
requires the release-native CLI architecture.
`images.layer` (`DUDE_LAYER_IMAGE`) is an operator override by digest;
with it set the builder builds no layer and every process uses it. Before the
first layer is published (a fresh install whose builder has not started, or
failed), the image library is off and says the builder has not published a
dude layer yet. A builder that cannot build or push the layer exits non-zero
with the reason.

### Private agent images

lux logs its runners in to a registry per Run (lux's `docs/runspec.md`,
"Private registries"). `DUDE_REGISTRY_AUTH` says where dude gets that
login:

- `none` (the default): no login; the image must be pullable as is.
- `ecr`: `DUDE_AGENT_IMAGE` must be in ECR
  (`<account>.dkr.ecr.<region>.amazonaws.com/…`), or the orchestrator
  refuses to start. It calls `ecr:GetAuthorizationToken` through the AWS
  default credential chain: on EC2, the instance role, which needs that
  permission, and `ecr:BatchGetImage` plus `ecr:GetDownloadUrlForLayer` on
  the repository for the runners' pull. A token lasts 12 hours; dude
  reuses it until an hour before it expires. Set `DUDE_ECR_ROLE_ARN`
  (recommended; see below) to mint tokens as a pull-only role instead.
- `static`: `DUDE_REGISTRY` (a host with an optional port, e.g. `ghcr.io`;
  no scheme or path) and `DUDE_REGISTRY_CREDENTIAL` (`user:password`, or
  a bare token, which lux sends as the password with the user `lux`), for
  GHCR and other registries with long-lived tokens.

#### A pull-only role for ECR

An ECR token carries every ECR permission of the identity that minted it,
and it reaches every runner a Run lands on. A host role that builds and
pushes images would hand runners a token that can push too. Mint as a role
that can only pull:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    { "Effect": "Allow", "Action": "ecr:GetAuthorizationToken", "Resource": "*" },
    {
      "Effect": "Allow",
      "Action": ["ecr:BatchGetImage", "ecr:GetDownloadUrlForLayer", "ecr:BatchCheckLayerAvailability"],
      "Resource": "arn:aws:ecr:<region>:<account>:repository/<agent-image-repository>"
    }
  ]
}
```

Its trust policy must let the host role assume it, and the host role needs
`sts:AssumeRole` on the pull role's ARN. Set
`DUDE_ECR_ROLE_ARN=arn:aws:iam::<account>:role/<name>` with
`DUDE_REGISTRY_AUTH=ecr`: the orchestrator refuses to start if the ARN is
malformed or the mode is not `ecr`. It assumes the role through STS with the
host's credentials, reuses the role's credentials until five minutes before
they expire, and calls `GetAuthorizationToken` with them. At startup it logs
which identity mints tokens (`minted_by`: the role's ARN, or
`host credentials`). A failed `AssumeRole` is treated as a failed mint (below):
starts and resumes wait and are retried, and no token is minted with the
host's credentials instead.

The login goes to lux as the secret `DUDE_REGISTRY_AUTH`, on the Run's
submit and again on every resume (lux keeps no secret), so a Run parked
for days resumes with a new token. This holds for every lux Run dude
starts: agents' phase Runs and branch previews alike. A preview runs its
project's preview image, else its `runtimeImage`, else `DUDE_AGENT_IMAGE`,
and is resumed, when a person starts a server on a parked one, with a
fresh login. The login is the runner's: it never enters the container.
dude neither logs nor stores it. Only images in that registry get it: a
project whose `runtimeImage` or preview image is elsewhere (`node:22` from
Docker Hub) pulls without.
A Run is resumed with the login it was started with: one started without a
login resumes without. One started with a login waits, paused, until the
same login is configured again: if the orchestrator restarts with
`DUDE_REGISTRY_AUTH=none`, or logging in to another registry, its resume is
not sent to lux, the orchestrator logs a warning naming the registry and
`DUDE_REGISTRY_AUTH`, and checks again every minute. Restore the setting
and restart, and the Run resumes with a fresh token. A parked preview in
the same state stays parked, its requested servers kept, with a `parked
preview not resumed` warning, and is checked again every minute.

A failed mint (`AssumeRole` or `GetAuthorizationToken`) holds back every
start and resume that needs the login: Runs stay pending or paused and
previews parked; none is submitted or resumed without it, and none fails
for it. The provider backs off once for all of them: while the back-off
lasts, no AWS call is made, however many Runs wait. A failure that may pass
(ECR or STS unreachable, throttled, a 5xx) is retried after 5 seconds,
doubling to 5 minutes, with jitter, and logged as a warning on its first
failure. A refusal only an operator fixes (`AccessDenied` from STS,
`AccessDeniedException` from ECR, an unknown access key, STS disabled in
the region) is logged once at **error** level (`registry login refused by
AWS`) and retried every 15 minutes, so a fixed IAM policy or trust takes
effect without a restart. A new token must be valid for more than an hour;
one that is not (clock skew) is a failed mint too.

### lux version for private images

`image.registryAuth` and the runner-only secret it names are new in lux's
RunSpec. Both lux's control plane (`luxd`) and **every runner** that can
take a dude Run must understand them. A control plane without them
refuses the submit or drops the login (lux's current schema rejects unknown
fields: `additionalProperties: false`). A runner without them cannot pull the
private image, and a resume can land on any runner.
The OpenAPI document dude was built against (lux `main`, `info.version:
dev`) pins no release, so the minimum version cannot be stated here:
**verify** it in lux's changelog, as the first lux release whose
`Image` schema has `registryAuth` and whose `Secret` has `runnerOnly`, and
check the running version of `luxd` and of each runner host.

Upgrade or drain every runner host before setting `DUDE_REGISTRY_AUTH` to
`ecr` or `static`, or pointing `DUDE_AGENT_IMAGE` at a private registry.

### lux version for fresh git credentials

A release whose `FEATURES` lists `git-credentials` sends a `credentials`
map, a freshly minted token for each of the Run's repositories, on every
push and sync it asks of lux (`POST /v1/runs/{id}/push`,
`POST /v1/runs/{id}/sync`). A GitHub App's tokens last an hour, so a Run
that outlives the token it started with needs this to keep pushing.

Upgrade lux **before** deploying such a release: **luxd first, then the
runners**.

- A luxd older than the field refuses it, 422: phases' pushes are retried
  without end, a conductor's publish is refused, and syncs are skipped.
  dude does not probe for it.
- A runner older than it, behind an upgraded luxd, answers 409
  `git_credentials_unsupported`. dude then asks again without credentials
  and logs one warning per process: the runner pushes with the token the
  Run was started or last resumed with. A PAT's still works. A GitHub App's
  expires within the hour, so finish upgrading the runners.

**Several luxds.** lux carries a credentialed push or sync to the Run's
host over the connection that host's runner keeps to one luxd. A luxd
without that connection answers 503 `host_unreachable`. dude treats that
as transient and asks again later, so with several luxds and no affinity
a push may wait several attempts, or keep missing. Point dude's lux URL
at a single luxd, or at a load balancer that routes each Run's requests
sticky to the luxd its runner is connected to.

## Processes

| Process | Runs as DB role | Listens on | Reachable from |
| --- | --- | --- | --- |
| `dude-backend` | `dude_app` | `PORT` (3000), all interfaces | The internet: people, and GitHub's webhooks at `/v1/webhooks/github/<org>` |
| `dude-orchestrator`, internal API | `dude_app` | `DUDE_ORCHESTRATOR_LISTEN` (127.0.0.1:3100) | The backend only |
| `dude-orchestrator`, agent tools | `dude_app` | `DUDE_TOOLS_LISTEN` (off unless set) | lux runner hosts, where agents' containers run; never the internet |
| `dude-migrate` | the owner | — | — |

The backend runs no background work; the orchestrator runs all of it.
Neither keeps anything on local disk. Run one orchestrator: its loops claim
work through the database, but only one has ever been run at a time.

### Bun

The release's `dude-backend` and `dude-migrate` carry their own Bun (the
version pinned in `.github/workflows/release.yml`); nothing else is
installed. Run from source, the backend needs **Bun 1.4.0 or later**
(`engines.bun` in `package.json`). Bun 1.3.x's S3 client fails every
upload to a store that answers `Connection: close`, as versitygw does: the
object is stored, but Bun reports `ConnectionClosed` and the upload answers
500. With `s3.bucket` set, the backend refuses to start on an earlier Bun,
naming the version it needs; without it, no S3 request is made and it
starts.

### git

The orchestrator runs `git merge-file` (git 2.44 or later, for its
`--diff-algorithm`) to judge a base merge GitHub made on a task branch
where both sides edited one file: it re-merges that file and compares the
result with GitHub's. `git` must be on the orchestrator's `PATH`. Without
it, or with an older git, such a merge is not adopted: the writer's move
is refused, as for any other move of the branch, and the
orchestrator logs `re-merging a file both sides of a base merge changed
failed`.

The orchestrator reaches out to `LUX_URL`, to GitHub's API
(`https://api.github.com`, or the organization's stored `apiBaseUrl`), to
ECR's API (`api.ecr.<region>.amazonaws.com`) and the instance metadata
service with `DUDE_REGISTRY_AUTH=ecr`, STS (`sts.<region>.amazonaws.com`)
with `DUDE_ECR_ROLE_ARN`, and
to the push services of browsers that asked for notifications. The backend
reaches out to the orchestrator, and to GitHub's API when a person verifies
a stored credential.

## Agent network

What an agent's Run may reach from inside its container is lux's
`network.egress` (default deny). dude builds it per Run, when the Run is
submitted (`phases.RunEgress`, `egress` in `internal/phases/spec.go`):

- the operator's `agent.egress`, under every organisation;
- the organisation's list (Organisation settings → **Network**), and the
  project's own (Project settings → **Network**) on top of it, or with
  **Only this project's list** the project's alone;
- always the model's host (`llm.url`) and dude's tools;
- on OpenCode, `mcp.exa.ai` (its web search, below); no other harness gets it.

`*` anywhere in the operator's or the organisation's list (the page's
**Anywhere** switch) makes the Run unrestricted; a project on its own list
leaves its organisation's `*` out with the rest of that list. An entry is a
hostname, an address, a CIDR range or a lux wildcard `*.example.com` (every
name under `example.com`, not `example.com` itself: list the apex too).
The API refuses anything lux would, and the orchestrator refuses to start
on an `agent.egress` entry lux would. A change reaches Runs submitted
after it: lux cannot change a live Run's rules, and a Run keeps what it was
submitted with (`runs.network`) through its resumes. A session's agent gets
its organisation's list.

**Web search** is on for every role on every harness, whatever the Run's
network; per-role control comes with agent capabilities. Search is not
fetch: a Run on a list still reaches only its list. Claude Code's WebSearch
and Codex's hosted search tool run server-side, through the LLM proxy, so
egress never sees them. Codex has `web_search = "live"` pinned on every
Run, in `config.toml` and as `-c`; a tier's `-c web_search` replaces it,
except on a brainstorm that may reach any host, where it stays live.
OpenCode gets `OPENCODE_ENABLE_EXA=1` (1.x) and `"websearch":{"provider":"exa"}`
in its inline config (2.x, which ignores the variable), and its websearch
tool calls Exa's keyless MCP server (`https://mcp.exa.ai/mcp`) from the
container: Exa, a third party, sees every query. That is why `mcp.exa.ai`
is on every OpenCode Run's list, recorded in `runs.network` with the rest.
A role without native web search gets neither, and `"websearch": false`,
which removes OpenCode 2's tool (with no provider chosen it would ask a
form nothing can answer).

**Brainstorm sessions** (Organisation settings → Network, owners and
admins, off by default; `organizations.brainstorm_anywhere`, migration 109):
on, a brainstorm Run of the organisation is submitted unrestricted,
whatever its list or the operator's says, so it can read the web. Every
brainstorm's instruction file (`/workspace/AGENTS.md`, which no saved
prompt can cut short) says what its harness reaches of the web, from the
same values its spec is built with (`phases.runWeb`): unrestricted, with
both tools, "You can read the web: search for and fetch public pages when
the conversation needs facts from outside the linked repositories. Say
where each fact came from, with its URL."; on a list, whether it can search
and the list's hosts it can fetch from (never the model's, dude's tools'
or Exa's); on Codex, which has no fetch tool, that it cannot fetch; with
neither, that the session has no web access and the person can paste the
text. The web a session's agent was submitted with is kept on the Run
(`runs.web`, migration 171); a later agent of the same session whose web
differs (the setting changed, another harness, a tier's Codex
`web_search`) is told so in its first message, since its briefing replays
the earlier agent's searches and fetches.
A brainstorm made unrestricted by `*` in the operator's or the
organisation's list, with the setting off, gets the same (any host, the web
line and Codex's search forced live). Every other role keeps the lists. The
settings API carries it as
`network.brainstorm` (`{anywhere}` on read, a boolean in a patch, refused on
a project's); `network.effective` stays what other roles get. What it
risks: anything a page says can steer the agent, and a brainstorm holds
read-only checkouts of its session's repositories and the model key, which
a malicious page could talk it into sending out. Like the lists, a change
reaches brainstorm Runs submitted after it, either way: a brainstorm already
started, running or parked, keeps the network it had (any host or the list,
`runs.network`) through its resumes until its session starts a new agent;
briefed again after a lost conversation, it is told what that network
allows.

lux reports every distinct name a Run looks up as a `dns` event. dude says
each one lux refused once on the Run (`agent.network.refused`), and for a
project's Run keeps it (`agent_egress_refusals`, one row per Run and name),
up to 100 names a Run: the project's Network page lists the last 7 days'
under **Refused recently**, in how many Runs, with Allow, and a
tool call whose output names one carries a note with **Allow for
<project>** (`POST /v1/projects/:id/network/allow`).

Branch previews keep their own allowlist (Project settings → Servers).

## Branch previews

A branch preview serves a task's branch with the project's servers marked
to start in previews. With a lux that serves previews (its
`preview.domain`), each of those servers is a **lux server of its own**
(lux's `/v1/servers`, marcioapm/lux#41) at a hostname dude chooses, one DNS
label under the preview domain:

```
<server>-<task key>-<project slug>.<preview domain>     web-jerv-2-jervasion.preview-absmartly.dev
```

The domain's wildcard certificate need cover one level only. Each part is
lowercased with anything outside `a-z0-9` made `-`; a label longer than 63
characters is cut and ends in `-` and 8 hex characters of a hash of the
server's name and the task's and project's ids, so it is stable and
distinct. A project's slug and key are each unique in its organization and
never change (a task's key is its project's key and a number, see
[CONTRIBUTING](CONTRIBUTING.md#hierarchy)), so two of its tasks never share
a name; another
organization's project of the same slug may hold the name, and lux refusing
a hostname another server has (`hostname_taken`) makes dude choose a
second, hashed one. A server keeps the hostname it was created at:
previews made before names used key and slug keep their id-based ones. dude
keeps lux's server id, stores the full hostname and URL lux returns, and
finds a preview's servers by their `dude.preview` label; it never reads a
hostname back.

Every Run and server dude submits to lux carries `app=dude`, so lux can
name dude as the tool behind a cost. Labels are set when lux creates a Run
or server and a resume sends none, so those created before this label was
added keep their old labels until they are replaced.

- **Declaring a preview** creates its servers (`wake: request`, `lifetime:
  owner`, `idleAfter` the project's idle limit, `expireAfter` 30 days,
  labels `app=dude`, `dude.org`, `dude.project`, `dude.task`,
  `dude.preview`) and nothing else: no Run, no host.
- **Opening a URL** (signed in to lux's previews) shows lux's waking page,
  and lux tells dude on its event feed (`GET /v1/events`). dude resumes the
  preview's Run, every checkout synced to the task's branch, or, the first
  time, submits one and attaches the servers. A Run lux refuses to resume
  (a 4xx: `no_snapshot`, `not_resumable`, `secrets_required`), or no longer
  has, or that can never run again (`succeeded`, `cancelled`), is replaced:
  a new Run is submitted and the servers attached to it. The page drops into
  the app once it serves.
- **A Run that fails to start**: lux took the resume or the submit, and the
  Run then ended `failed` or `lost` before it ran (a container that would
  not start, an image that would not pull, a host lost mid-start). Resuming
  it would repeat what failed, so the next wake cancels it and submits a new
  Run instead. dude asks for that wake itself, after 1 s, then 2 s, so
  whoever is on the waking page gets the new Run: up to 3 starts in a row
  for one request. After the third, dude stops. The preview shows asleep,
  with the error (`the preview's Run failed to start (<lux's reason>) 3
  times in a row`), and lux's page says "no answer" once its configured wake
  timeout passes. From then on each new request, a person starting a server
  or a URL opened after "no answer", tries one more new Run. The count
  resets once a start runs. A Run that ran and then crashed or lost its
  host is resumed from its snapshot as before: only a start that never ran
  counts. "Never ran" is read from lux's own order of the Run's events
  (`runs.lux_start_event`, `runs.lux_ran_event`): no `running` since the
  `resuming` (or the new Run's first event) that began the start. It does
  not depend on dude's status, or on whether the feed or the wake's own
  answer from lux is recorded first; each event is applied once.
- **Unused**: lux reports a server idle after `idleAfter` without a
  request; once every server of the preview is, dude stops the Run (its
  checkout and state volume kept for the next wake). lux reports idleness
  only for a server that is ready, so one that never becomes ready
  (starting or unreachable) counts as idle once it has had no request for
  `idleAfter`, and an exited one at once.
- **Containers kept while asleep**: a preview whose image can run
  containers (a library image's version that can, or `DUDE_AGENT_IMAGE`
  with `agent.nested_containers`) asks lux for nested containers and gets a
  `state` volume over the engines' store (`/home/agent/.local/share`, with
  `XDG_DATA_HOME` set to it): its images, containers and data survive a
  park, at the cost of a larger snapshot. It runs only on a host whose
  runner offers nested containers; until one does, its Servers tab says it
  waits for one. See [the image library](design/images.md#can-run-containers).
- **Marked as a preview**: every preview Run (a task's or a branch's,
  nested or not) has `DUDE_PREVIEW=1` in its Run env, so its init (the
  repositories' setup scripts), its servers and every exec session see it;
  an agent's Run never has it. A setup script should test `DUDE_PREVIEW`
  rather than `XDG_DATA_HOME`, which only nested previews get.
- **A new commit** on the task's branch (an agent's, or a push the forge
  reports on its pull request) is synced into a running preview at once; a
  sleeping one gets it on its next wake.
- **Ending**: a preview nobody has opened for `previews.reap_after`
  (default 7 days), a stopped one, or one whose task is done, failed or
  aborted has its lux servers deleted — their URLs then say "This preview
  is gone" — and then its Run cancelled. lux's own 30-day expiry is the
  safety net; a server lux expires or someone deletes ends its preview.
- **A branch preview** (`dude preview create PROJECT BRANCH`, no task)
  ends when its branch is deleted (GitHub's `push` with `deleted`, or
  `delete`, on the project's first repository; a daily check asks GitHub
  as the backstop and ends it only on a definite not-found), when stopped,
  or after 30 days unused (`previews.reap_after` does not apply); lux's
  expiry for its servers is 45 days. It needs the repository webhook (or
  the GitHub App) to deliver `push` and `delete`: the reconciler's webhook
  repair updates hooks registered before dude asked for them, a few
  repositories per pass; an App's subscriptions are its owner's to change
  ([github](github.md#github-app)).

**Wake timeouts (Project settings → Servers → Branch previews).**
`firstWakeTimeoutMinutes` defaults to **15** until any server of the preview
has been ready once; `wakeTimeoutMinutes` defaults to **5** for later wakes.
Both take whole minutes from **1 to 120** (lux accepts 1 second to 24 hours).
Older saved settings read these defaults. PUT replaces the whole settings
object; omitted fields reset to their defaults. GET project servers includes
both fields. These control lux's waking page, not the Run's lifetime or the
idle timeout. In lux, a starting Run or process keeps the page waking even
past the wake window; "no answer" means no Run came up.

The first ready is stored durably on the preview (`runs.preview_ready_at`),
not inferred from a Run becoming running or lux's `readySince` (cleared on
stop). The sweep patches existing servers after ready and after settings
changes, including sleeping previews. It never shortens an open wake:
lux applies a timeout change immediately against the original wake time,
so shortening waits until the wake is over. A preview from before this
setting gets the longer timeout until it next becomes ready.

**When a recipe change reaches a preview.** A preview's servers are made
what the project's recipes say at each wake, before lux starts them, and
when it is declared: a request to an asleep preview's URL starts it with
the recipe as it is now, whether its Run is resumed, replaced or submitted.
A server whose port, command, setup, working directory or env changed is
updated in lux (`PATCH /v1/servers/{id}`, only the fields that differ;
nothing when none do); a recipe newly marked to start in previews gets a
server; one removed, or no longer started in previews, has its server
deleted, and a preview left with none ends. A preview running when the
recipe is saved keeps what it started with until it next sleeps and wakes.
Preview secrets (project secrets given to Previews, see Project secrets)
are not part of a recipe: a new value reaches previews when
they next wake, as before. On a lux without `preview.domain`, previews start
at once and keep the servers they were declared with; a recipe change
reaches the next preview.

**A preview's servers know each other's URLs.** Every server of a wakeable
preview gets one env var per server the preview starts, itself included:

```
DUDE_SERVER_URL_<NAME>=<that server's address, as lux reports it>     DUDE_SERVER_URL_DEMO_MAN=https://demo-man-jerv-2-jervasion.preview-absmartly.dev
```

`<NAME>` is the recipe's name upper-cased, `-` as `_`. The address is the
one lux reports for that server (a hashed or `hostname_taken`-salted one
included), so a recipe need not hard-code a sibling's URL, which would point
every branch's preview at one preview. It is lux's `url` when that is valid:
`https`, a complete hostname (two or more DNS labels of letters, digits and `-`,
none starting or ending in `-`, 253 characters at most), an optional port
and an optional path, and no userinfo, query or fragment (not even an empty
`?` or `#`). Otherwise it is `https://<hostname>` when lux's `hostname` is
complete. A server lux reports only a bare label for (no complete address)
gets no URL, and its siblings are not told one: dude never guesses lux's
domain. This holds whether dude sends lux full names or bare labels (lux
resolving the preview domain itself). They are set when the preview is
declared and kept right at each wake, before lux starts the servers: a
recipe added appears in every server's env, one removed disappears. A
server whose recipe lux would refuse (one saved before dude refused it,
such as an `LUX_*` env) is not updated, so its own vars can go stale; its
siblings are still told its URL. A recipe that sets a `DUDE_SERVER_URL_*`
itself keeps its own value. An old-style preview (no preview domain) and a
task's own Run get none.

The same `DUDE_SERVER_URL_*` vars are in the Run env of every Run a
wakeable preview submits (its first wake, and each new Run that replaces
one), so init, exec sessions and any other process of the preview see them
too, not only its servers. They are the addresses as of that submit, when
every server already exists. A wake that resumes the Run keeps its env, so
a server added or removed since shows up there only in the next new Run;
each server's own env is still made right at every wake, as above. A
server's own env is over the Run's, so a recipe that sets a
`DUDE_SERVER_URL_*` still wins for that server; init and exec sessions see
dude's value.

Every orchestrator follows the feed; each event is applied once, keyed in
the database, and a wake is acted on by one orchestrator. The feed's
position is kept in `lux_feed`: the highest event id whose lux time is
more than 15 seconds old (lux can commit a lower id after a higher one for
up to its 10-second feed settle), written at most once a second. A restart
replays at most that much, applied once, and misses no event.

**Requirements.** dude needs a lux with `/v1/servers`: the orchestrator
refuses to start against an older one (404 or 405 there), naming the
release. A lux that does not answer at startup is asked again, backing off
to once a minute, rather than stopping the orchestrator. When lux reports
`previews: true` in `GET /v1/whoami`, dude sends only the DNS label and lux
appends its domain. `previews.domain` (`DUDE_PREVIEW_DOMAIN`) is optional,
including when Cloudflare Access makes lux's `previewDomain` null. If set,
it must still match a domain lux reports; if lux reports null, dude ignores
the setting for naming and logs that at INFO. Startup logs the naming mode.
`previews: false` disables wake-on-request previews.

For an older lux without the `previews` field, dude sends full hostnames:
`previews.domain` is needed only if lux's `previewDomain` is null; otherwise
lux's domain is used. A configured domain must match lux's when both are
available. Without either, previews keep the old path below.

**Switching over.** Previews created before this release, and previews of
a project with no server marked to start in previews, keep the old path
until they end: a Run with its servers in its spec, at
`<server>-<run>.<domain>`, parked by dude after the project's idle limit
and woken by a person starting a server. Nothing is migrated: stop and
start an old preview to move it to the new path.

### Commenting on previews

People comment on a branch preview's pages through a script the page loads
from dude's own origin. dude has lux add one tag to every wakeable preview
server (lux's `inject`):

```html
<script src="<auth.public_url>/feedback/overlay.js" data-dude-origin="<auth.public_url>" async></script>
```

It names dude's origin and nothing else: no task, Run, person or key. lux
adds it only to a page a browser navigates to that the server answers
`200` with `text/html`, so a server that serves an API is never touched.

It needs both:

- **`auth.public_url`** set, read by the orchestrator as well as the
  backend, with any `auth.provider`;
- **lux v0.1.32 or later**, whose `GET /v1/whoami` says `serverInject`.

Without either, no inject is sent to lux, and a task's servers say why
(`commenting: {available: false, reason: "public_url" | "lux"}`). The
orchestrator logs at startup whether commenting is on, and if not, which
one is missing. Turning it off leaves on a server the tag it already has.
A `public_url` that is not an https origin (no path, an ASCII host: an
internationalised name as punycode; a fully qualified name's trailing dot
is kept, an IPv4 address's is refused) never stops the orchestrator: it
starts with commenting off, logs why, and `validate` prints it as a
warning.

The tag is put on a server when it is created and at each wake, before
lux starts it, and on a person's start or restart of it. A server running
when commenting was turned on, or `auth.public_url` changed, serves its
pages without the current tag and shows as needing a restart
(`needsRestart`); dude does not restart it on its own. An asleep server
gets the tag at its next wake.

`/feedback/overlay.js` is served to anyone with no credential, like every
file of the web app, and an unknown path under `/feedback/` is a 404, never
`index.html`. Behind Cloudflare Access, give exactly that path a **Bypass**
policy: a preview page's request carries no Access cookie for dude's
origin, and Access would answer it with its sign-in page. Nothing else
needs one.

A comment's picture is an upload the comment names. The backend's sweeper
keeps it while any comment, draft or submitted, names it; once none does,
it is swept like any upload never sent, on the first pass a day after its
upload.

Old-style previews (`wakeable = false`) and agents' servers get no tag.

## Project secrets

A project's secrets (Project settings → Servers → Secrets) are environment
variables a project's previews and agents need and its repository must not
hold: a test database's password, a seed script's API key. Each names who
gets it: **Previews** (a preview's servers and setup scripts), **Tester**,
**Implementer**, **Fixer**, **Simplifier**, **Reviewer**; a new one starts
with Previews and Tester, and one saved before agents could get secrets is
Previews only. The **conductor and a session's brainstorm never get one**,
whatever is ticked: they read text anyone can write, such as pull request
comments. Values are stored as `forge_credentials` are (plain text under
row-level security, never answered to a client: the API shows the last 4
characters).

**Delivery.** A Run of a ticked phase gets the secret as a lux env secret,
as dude's own LLM key is. The Run records the names it was given
(`runs.project_secret_names`, the header's "N secrets" chip and one
`run.secrets.given` event, names only) and keeps a copy of the exact values
(`run_project_secrets`) while its output may still need redacting. The
names and copy are written before lux is asked to start the Run, so its
first output is redacted with them. A submit retried after a lost answer
only adds to them (lux's Run may be any attempt's, with a name since
unticked or a value since rotated); once lux answers, the names are trimmed
to those its Run declares, each keeping every value an attempt sent. Both
are dropped if lux refuses the submit. A change
reaches Runs that start after it; a running one keeps what it has. A
resume gives a Run the current value of every name it was given (never one
added since) and adds those values to its copy, which keeps every value
it held before: the resumed Run's checkout, commits and conversation may
still hold an earlier one. A name since removed, or no longer
given to its phase, cannot be supplied and lux would refuse the resume, so
dude retires that Run and starts a fresh one of the phase in its slot
(`run.restarted` by dude), which is no failure. The copy outlives the
Run's end for as long as something can still produce or read its output:
while its output (pushed work, final diff, files it published) is being
collected; while it is kept to be resumed or for its next round, which
takes the copy over with its lux Run (`keep_stopped`); and for 30 days
after it ended if it published a text file, which is redacted each time
it is served, or is a failed or aborted writer whose commits `recover_run`
may still push. Otherwise it is deleted once its output is collected; a
copy its collection missed (given up on, or the orchestrator stopped in
between) is deleted by a sweep from an hour after the Run ended, once
none of the above keeps it. The 30 days are a fixed retention, not a
setting.

A Run given secrets whose copy is gone (after those 30 days, or a
completed writer once collected) can no longer be checked for a value it
held and that was rotated since, so `recover_run` refuses it ("dude no
longer holds every value it was given"); a recovery already accepted
whose copy goes before the worker scans its commits ends `refused` with
the same reason, unpushed, and the conductor is told. Its commits may
hold a value dude can no longer check for: anything taken from lux's
checkpoint by hand must be checked for secrets before it is pushed
anywhere. A Run given no secrets is still recovered. Past those 30 days a
text file the Run published is still served, redacted with the values in
force then: a value rotated since is not caught there.

**Redaction.** dude replaces each value a Run was given — raw, base64
(standard, unpadded, URL), URL-escaped, hex and JSON-escaped (also twice,
as JSON inside a JSON string) — with
`[REDACTED:NAME]` wherever it stores or shows the Run's text: its tool calls
and their output, messages, thoughts, plans and failure reasons in the
ledger; what it passes to dude's tools (questions, notes, pull request
replies, findings, tasks); its diff; and its text files as dude serves them
(a changed file is served without lux's checksum, at its redacted length;
at most 32 MiB is read to redact). A value rotated during the Run is still
caught. Values shorter than 6 characters are not redacted (the dialog warns).
lux's shim redacts the Run's output stream too; dude redacts again at its
own boundary.

What is **not** redacted: binary files an agent publishes (images, videos,
archives) are served as stored; a value an agent transforms some other
way (reversed, split across lines, compressed, encrypted); anything the
agent sends straight to a host it may reach. Redaction is defence in
depth, not a guarantee. Give agents **dedicated, least-privilege
credentials** (a read-only test user, a sandbox key), and pair a secret
with the project's network allowlist (Agent network: for example
`*.snowflakecomputing.com`) so an agent can use it only where it should.

**No secret in a push.** Before dude asks lux to push a Run's work to its
branch on GitHub, it reads everything the push would send and looks for
every form of every value the Run was given: each commit since where the
checkout started (its message, author and committer, and every line it
adds, so a value committed and deleted later is still found), the
uncommitted changes, and the branch name. One found refuses the push: the
Run fails, kept for a resume, with `run.push.refused` and a reason naming
the secret and where (a file, or `commit message of <short sha>`), never
the value; its task escalates to its owner, and nothing retries it. Take
the value out of the files and their commits, then resume the agent or
retry the step. History over 7 MiB is not read and not pushed. Binary
files' contents are not checked.

Every pushing Run needs lux's word on where each checkout started (its
`git.checkout` event), which can arrive after the agent's turn has ended.
dude waits for it up to 2 minutes from the turn's end, pushing nothing
meanwhile; if it has not come by then, or lux reports the Run over first,
the Run fails kept with "lux never reported where the checkout started".

## Organisation secrets

An organisation's secrets (Organisation settings → Secrets) are project
secrets entered once for every project: a CLI's token, a package
registry's key. Each ticks who gets it, as a project secret does
(**Previews**, **Tester**, **Implementer**, **Fixer**, **Simplifier**,
**Reviewer**), and the ticks apply to every project's agents and previews.
One may be ticked for **nobody**: then only automations that pick it get
it. The conductor and brainstorm never get one. The organisation's admins
change them; every member reads their names, recipients and hints, on
Organisation settings → Secrets and on a project's Secrets, after its own,
read-only ("From Acme"). Stored as project secrets are
(`organization_secrets`, migration 210: plain text under row-level
security, never answered to a client, the last 4 characters shown; no
sweeper grant).

**A project secret of the same name wins** in that project: its agents,
previews and automations get the project's value, and the organisation's
row shows struck through on the project's list ("Overridden by this
project's GH_TOKEN"). The organisation's list says which projects have
their own.

**Automations.** An automation whose agent is its own, a command or a
server picks secrets on its Secrets: an organisation automation from the
organisation's, a project automation from both. An organisation pick whose
name the project also holds is the project's value at run start. One of
dude's agents picks none; it gets what its role is ticked for (the
Investigator, none). "Picked by" on the organisation's list, for its
admins, counts the automations that pick each one.

**Upgrading to migration 210 drops a preset automation's old picks.**
Before 210 one of dude's agents could pick project secrets; after it, it
gets what its role is ticked for. Each preset automation that held picks
gets one `automation.changed` event (system actor) whose
`changed.secretsDropped` names them, names only. To give the agent those
secrets again, tick its role (Tester, Reviewer) on each one.

**Delivery, redaction and push.** Exactly as for project secrets: a Run
records the names it was given and copies the values; dude redacts every
form of an organisation value in what it stores and serves, and refuses a
push holding one. A change reaches Runs that start after it.

## Incoming webhooks

An automation can run when anything POSTs JSON to its own URL:
`<dude's public URL>/v1/hooks/<hook id>`, served by the control plane with
no sign-in, like `/v1/webhooks/github/<org>`. It must be reachable from
the sender (a monitoring tool, a CI system); put it behind the same
ingress as the GitHub webhook. The hook id is unguessable (`hk_` and 16
random characters) and is not the secret: every request proves itself with
the automation's verification secret — an HMAC-SHA256 signature of the
body in a header, the secret in a header, or the secret as a URL query
parameter (which then shows in any proxy's access log: prefer the other
two where the sender can). dude shows the secret once, at Create or
Rotate, then only its last four characters. The page shows the URL at the
public URL the organisation's GitHub connection registered its webhooks at;
an organisation without one sees the origin the browser opened dude at,
which is the right one only when people and senders reach dude the same way.

**What it answers.** 202 once stored; 404 for an unknown hook (nothing
stored); 401 a wrong or missing secret; 413 a body over 1 MiB; 415 a body
that is not a JSON object (or one Postgres cannot store: a NUL character,
or nested more than 512 levels); 403 the automation is off; 429 over its
deliveries an hour (1–600, default 30). Only deliveries that started a run
or were sent to a run already going count, plus those not matched yet,
which hold a place until the loop decides; deliveries skipped because a
condition did not hold, and refused ones, do not. It answers before any agent
starts: the orchestrator's automations loop matches stored deliveries.

**What is stored, and for how long** (`incoming_deliveries`, migration
211, under row-level security). Every request to a known hook gets a row:
when, its verdict, its group key, its size, and its headers with the
values of the configured verification header, `Authorization`, cookies,
`x-amz-*` and any header named like a credential (token, secret,
signature, key, auth, password, credential) replaced by `••••`. An accepted request keeps
its JSON body and headers **30 days**; then a delivery a run holds keeps
its row (body and headers emptied) for the run's page, and any other
(skipped, or its run deleted) is deleted;
a refused one **never stores its body**, and its row is deleted after **7
days** (`automations.Retain`, hourly). The automation's Deliveries tab
lists the last 30 days.

**When flooded.** A header or query secret is checked before the body is
read, so a request without it costs no body read. A request refused for
its secret keeps **no headers**, only its time and size. Each automation
stores at most **100 refused rows a clock hour**; past that a refusal
writes no row, only adds one to a per-hour, per-code count
(`incoming_refusals`, kept 7 days), and is answered the same
401/413/415/403/429. The Deliveries tab says "N more refused this hour".
So a flood without the secret writes at most 100 rows and one count row
an hour per automation; it still costs one indexed hook lookup and one
small write per request, so put a per-IP rate limit at the ingress if a
hook id leaks to someone hostile.

**Upgrading to migration 212** adds the table, the hook lookup the public
route uses before it knows the organisation (`incoming_hook`, security
definer, answering only what verification needs), and
`automation_github_verdicts` (what each GitHub delivery came to per
automation, for the GitHub automations' Deliveries tab; gone with the
delivery after 30 days). Nothing is backfilled.

## Postgres

Postgres 17 with the pgvector extension is what the tests run against
(`pgvector/pgvector:pg17-trixie`, the same Debian as `postgres:17`, so an
existing database keeps its collation): memory's index needs it
(migration 054 creates the extension). pgvector is not a trusted extension,
so creating it needs a superuser: where the owner below is not one (a
managed Postgres, RDS, Cloud SQL), a superuser creates it once in dude's
database, `CREATE EXTENSION vector;`, before the first migration that needs
it (054), and on a managed service it must be allowed there first. One
database, two login roles:

- **The owner** (e.g. `dude`) runs `dude-migrate`, and nothing else. It must
  bypass row-level security (`SUPERUSER` or `BYPASSRLS`): `dude-migrate`
  refuses to apply anything otherwise, since data changes in a migration
  would silently touch no rows. It must be able to create roles: migrations
  create `dude_app` and `dude_sweeper`.
- **`dude_app`** is what `dude-backend` and `dude-orchestrator` connect as.
  It has neither `SUPERUSER` nor `BYPASSRLS`, so row-level security is the
  tenant boundary. Migrations create it with the password `dude_app`: set
  your own (`ALTER ROLE dude_app PASSWORD …`) as the owner, once, after the
  first migration.
- `dude_sweeper` has no login. The orchestrator switches to it
  (`SET LOCAL ROLE`) for sweeps that cross organizations.

The backend holds one connection outside its pool on `LISTEN` for new
events, which is what makes the UI live. Point it at Postgres directly or at
a session-mode pool; `LISTEN` does not work through PgBouncer in transaction
mode.

The orchestrator's database URL has the same requirement. When dude pushes
a fix to an open pull request, it asks reviewers again under a session
advisory lock that spans several transactions and the GitHub calls between
them. Through transaction-mode pooling those statements land on different
server sessions, so the lock serializes nothing. The orchestrator logs
`re-request lock was not held by its own session at unlock` when it sees
this. Each re-request in progress holds one connection of the
orchestrator's pool while GitHub answers. A quarter of the pool, rounded
down, may do so at once, at least 1 and at most 8: one for a pool of 2 to
7. A step past that waits and tries again without touching the database.
The orchestrator therefore needs a pool of at least 2 connections (the
default is the larger of 4 and the number of CPUs); it refuses to start
with `pool_max_conns=1` in its database URL, and `dude-orchestrator
validate` reports the same.

## Upgrading

1. Verify the tarball against `SHA256SUMS` and unpack it beside the running
   release. If its `FEATURES` lists `validate`, run both `validate`s
   ([below](#validating-a-configuration)) and stop on a failure.
2. Run the new `dude-migrate` with `DATABASE_URL` as the owner. It applies
   what is new, each file in a transaction, and is safe to run again. It
   refuses a migration whose file changed after it was applied.
   `dude-migrate --status` lists applied and pending migrations.
   A file whose first line is `-- dude:no-transaction` runs outside a
   transaction: one statement Postgres refuses inside one, such as
   `CREATE INDEX CONCURRENTLY` (076 builds `runs_conductor_run_idx` so,
   without blocking Runs). It is recorded once it succeeds; if the process
   dies in between, the next run repeats it, which its `IF NOT EXISTS`
   makes a no-op. A concurrent build interrupted part-way leaves an invalid
   index: drop it (`DROP INDEX CONCURRENTLY runs_conductor_run_idx`, or 107's
   `sessions_tier_idx`, or 108's `directives_resends_idx`) and run
   `dude-migrate` again.
   A migration that adds a uniqueness rule checks the data first and stops,
   naming what breaks it, before anything changes: 094 for two repositories
   of a project checked out under one name (rename one), 095 for two
   projects of an organisation under one key, ignoring case (`UPDATE
   projects SET key_prefix = '<another>' WHERE id = '<one of them>'`, as the
   owner). Fix each pair it lists and run `dude-migrate` again.
3. Switch to the new release and, if the agent image was rebuilt with the
   new `dude` CLI, set `DUDE_AGENT_IMAGE` to its digest; then restart
   `dude-orchestrator` and `dude-backend`.
   A Run that has started keeps its image across resumes.

Between steps 2 and 3 the old processes run against the new schema.

### Validating a configuration

Before migrating or switching, run the new release's `validate` against the
host's real configuration, as the service user with the services'
environment files (only if its `FEATURES` lists `validate`):

```
dude-orchestrator validate
dude-backend validate
```

Each reads the configuration exactly as its startup does (`DUDE_CONFIG`,
else `/etc/dude/dude.toml`, and the environment) and runs every check
startup makes before it opens a connection: unknown keys, types and
values, required settings, and for the orchestrator durations, the machine
rate, embeddings and their dimensions, the registry login's inputs and the
LLM URL; for the backend, the whole `[auth]` section. It connects to
nothing (Postgres, lux, S3, the LLM, AWS, Cloudflare), listens on nothing,
writes nothing, and exits.

- Exit 0: `ok: <file>` (or `ok: no file`) on stdout; each loader warning
  (a secret in a readable file, a retired setting) on stderr as
  `warning: …`, naming keys, never values.
- Exit 1: startup's own error on stderr. Keep the running release.
- Exit 2: an unexpected argument; usage on stderr.

What it cannot check needs a connection: that the database, lux and the
rest are reachable and accept the credentials, and, with Cloudflare Access,
that `auth.default_organization` names an existing organization
(`dude-backend validate` says `not checked: default_organization exists`).
A migration that fails, or a service that fails to start, is still possible
after a clean validate.

### Turning on a registry login

Before the first `DUDE_REGISTRY_AUTH=ecr` (or `static`):

1. Upgrade lux's control plane and every runner host to a version with
   `image.registryAuth` ([lux version for private images](#lux-version-for-private-images)),
   or drain the hosts that cannot be upgraded.
2. Set the login and restart the orchestrator:
   - `ecr`: the IAM policies ([A pull-only role for ECR](#a-pull-only-role-for-ecr)),
     `DUDE_REGISTRY_AUTH=ecr`, `DUDE_ECR_ROLE_ARN` and `DUDE_AGENT_IMAGE`.
     Its startup log says `agent images are pulled with a registry login`
     with the expected `minted_by`, and no `registry login refused by AWS`
     error follows.
   - `static`: `DUDE_REGISTRY_AUTH=static`, `DUDE_REGISTRY` and
     `DUDE_REGISTRY_CREDENTIAL`, and no `DUDE_ECR_ROLE_ARN` (the
     orchestrator refuses to start with one). Its startup log says `agent
     images are pulled with a registry login`.
3. Against the real lux, with a project whose image is the private one:
   - start one Run, see it pull and start; pause it, resume it, and see it
     start again (a resume carries a new login);
   - start one branch preview, see its autostart server come up; let it
     park (or stop its servers), start a server on it, and see it resume.

   This is the contract check dude's own tests cannot make: they run
   against a fake lux, which accepts a spec real lux may refuse and never
   pulls an image. Also check, on a runner host, that the Run's container
   has no `DUDE_REGISTRY_AUTH` in its environment or files.
4. Only then point more projects at the private image.

## Configuration

Both processes read **one TOML file**: `DUDE_CONFIG` if it is set, else
`/etc/dude/dude.toml` if it exists, else none. [`dude.example.toml`](dude.example.toml)
lists every key with its default and its variable.

**Precedence.** Every setting has an environment variable, and a variable
that is set and not empty overrides the file's key; a key in neither is its
default. An empty string in the file (`listen = ""`) counts as unset, as an
empty variable does. Lists (`agent.egress`, `factory.logins`) are TOML arrays in the file
and comma-separated in the variable. Booleans in a variable are `true`,
`false`, `on`, `off`, `1` or `0`. With no file, the environment alone
configures dude, exactly as before the file existed. The backend relies on
Bun's TOML parser, which reads special float values (`inf`, `nan`) as 0, so
write ports as plain integers.

**Strict.** Each process stops at startup, naming the file key and variable,
on: `DUDE_CONFIG` set to a file it cannot read; a key neither process knows;
a value of the wrong type or an invalid value (from the file or the
variable) for a key it uses. Each process checks only the keys it uses, so
the backend accepts the orchestrator's sections and the reverse. A key only
the other process uses is that process's to refuse.

**Secret** marks a value that must be kept out of logs and out of files
others can read. Either process logs a warning at startup when the file is
readable by group or others (mode `0644`, `0640`) and holds a secret key; it
does not refuse to start.

| File key | Variable | Default | Used by | |
| --- | --- | --- | --- | --- |
| `database.url` | `DATABASE_URL` | required | both | Postgres, as `dude_app`. **Secret** (password). |
| `backend.port` | `PORT` | `3000` | backend | Listening port, on all interfaces. |
| `backend.web_dir` | `DUDE_WEB_DIR` | off | backend | Serve the web app from this directory: `<prefix>/share/dude/web`. Unset, the backend serves only the API. |
| `orchestrator.url` | `DUDE_ORCHESTRATOR_URL` | none | backend | The orchestrator's internal API, e.g. `http://127.0.0.1:3100`. Unset, anything that changes what runs answers 503. |
| `orchestrator.token` | `DUDE_ORCHESTRATOR_TOKEN` | required (orchestrator) | both | The token the backend authenticates with, the same in both; also signs agents' tool tokens unless `tools.key` is set. **Secret.** |
| `orchestrator.listen` | `DUDE_ORCHESTRATOR_LISTEN` | `127.0.0.1:3100` | orchestrator | Internal API address. |
| `orchestrator.pr_reconcile` | `DUDE_PR_RECONCILE` | `15m` | orchestrator | How often open pull requests are re-read as a backstop to webhooks (a Go duration). |
| `orchestrator.park_after` | `DUDE_PARK_AFTER` | the delivery policy's | orchestrator | Grace before a Run waiting on a person is parked, for projects that set none (a Go duration). Inside the grace a Run is never parked, and a note for it is delivered. Past the grace, a Run that dude still has an undelivered note for (a wake note, a steer; not one held for the person's answer) is not parked yet: the note is delivered and the agent takes its turn. That hold happens at most once per wait (the wait counted from the oldest open ask, or the Run's last resume from a park; lux's own take-up of a Run it has already placed again counts from the ask, and a park or a resume ends it): once a park has been held, the Run is parked as soon as that note's turn is over and it waits again, without a new grace, and any note that arrives after the hold waits for the person's answer, as it would have without the hold. A note that is sent after the hold ends it: the person's answer (or decision), or a note to a Run waiting only on a peer's reply or the checks gate, which hears it as a parked one would be resumed for it. The wait that note's turn ends in then has a full grace, as on main, even while an older ask (a peer wait, a blocking repository request) stays open. What serves the held note's turn does not end it: dude's nudge of that turn, a person's "Interrupt now" of a note, or a retry of the turn. A new steer sent as an interrupt (a person's or a conductor's) is a note like any other: sent after the hold, it ends it; queued after the hold while the person's ask is open, it waits for the answer. The hold is also bounded: a note whose send lux has refused for 2 minutes since its first try, or whose turn has not come 2 minutes after it was sent, no longer holds the park; and once the wait is two graces old, news no longer holds it, and the Run is parked once it has waited a grace, its news left for the answer. So the cost is at most one note's turn beyond the park the grace alone would make, per wait (and a sweep), or the 2 minutes for a note whose send or turn does not come. Notes that each arrive inside the grace, with no park held, keep the Run running, as they always did. A note that arrives after the park waits for the person's answer. A note delivered to a Run held at the checks gate ends its turn with a new report, which may cost another gate round, as a steer inside the grace does. |
| `orchestrator.idle_after` | `DUDE_IDLE_AFTER` | the delivery policy's | orchestrator | Quiet time before an idle Run is nudged and parked, for projects that set none. |
| `orchestrator.conductor_warm` | `DUDE_CONDUCTOR_WARM` | the delivery policy's | orchestrator | How long a task's conductor stays running after its turn before it is parked, for projects that set none. |
| `orchestrator.wake_window` | `DUDE_WAKE_WINDOW` | `15s` | orchestrator | How long reasons to wake a task's conductor are gathered after the last arrived, before one note delivers them (a Go duration). |
| `orchestrator.diff_every` | `DUDE_DIFF_EVERY` | `15s` | orchestrator | How often a working agent's diff is read besides after its edits. |
| `orchestrator.machine_usd_per_hour` | `DUDE_MACHINE_USD_PER_HOUR` | `0.20` | orchestrator | What an hour of a lux host costs, recorded with each Run; not negative. |
| `orchestrator.lux_cost_every` | `DUDE_LUX_COST_EVERY` | `2m` | orchestrator | How often an agent's Run's cost is read from lux (`GET /v1/runs/{id}/cost`), until lux reports it final or eight days after the Run ended; positive. |
| `orchestrator.keep_stopped` | `DUDE_KEEP_STOPPED` | `168h` | orchestrator | How long an aborted or failed agent Run is kept in lux (stopped, its workspace and conversation with it) so a person can resume it; then it is cancelled. Kept Runs count against lux's storage quota (a Go duration). |
| `s3.bucket` | `DUDE_S3_BUCKET` | off | both | The bucket people's photos, projects' images and the images people send agents (steers, answers, a task's prompt) are kept in. The backend writes and serves them; the orchestrator reads the images it gives lux. Unset, uploads answer 503, faces show initials, and the composer's attach button is off ("Image storage isn't set up"). |
| `s3.endpoint` | `DUDE_S3_ENDPOINT` | AWS | both | For MinIO, versitygw and other S3-compatible stores (path-style). versitygw needs Bun ≥ 1.4.0 (see [Bun](#bun)); the release has it. |
| `s3.region` | `DUDE_S3_REGION` | `us-east-1` | both | |
| `s3.access_key`, `s3.secret_key` | `DUDE_S3_ACCESS_KEY`, `DUDE_S3_SECRET_KEY` | off | both | Explicit credentials for local S3-compatible stores such as MinIO; set both. The secret key is a **secret**. Unset, each process obtains temporary EC2 instance-role credentials through IMDSv2; neither uses the AWS environment credential chain. The orchestrator needs `s3:GetObject` only; the backend `s3:PutObject`, `s3:GetObject` and `s3:DeleteObject`. |
| `lux.url` | `LUX_URL` | required | orchestrator | The lux control plane. |
| `lux.api_key` | `LUX_API_KEY` | required | orchestrator | A lux API key with the `run` scope. **Secret.** |
| `lux.console_url` | `LUX_CONSOLE_URL` | `lux.url` | orchestrator | lux's console, for the "Open terminal in lux" links on a task's servers (`<url>/runs/<luxRunId>/terminal`). |
| `previews.domain` | `DUDE_PREVIEW_DOMAIN` | optional; older lux's `previewDomain` | orchestrator | Needed only for lux predating relative hostnames when it does not report its domain. New lux receives only `<server>-<task key>-<project slug>` and returns the full hostname and URL (see [Branch previews](#branch-previews)). If set, must match a domain lux reports; ignored for naming when new lux reports null. |
| `previews.reap_after` | `DUDE_PREVIEW_REAP_AFTER` | `168h` | orchestrator | A task preview nobody has opened for this long is ended and its lux servers deleted; positive. Does not apply to taskless branch previews, which end after 30 days unused. lux's own `expireAfter` (30 days for tasks, 45 days for branches, set by dude) is the safety net. |
| `llm.url` | `DUDE_LLM_URL` | none | orchestrator | The LLM API agents use, as a base URL before the API path, e.g. `https://llmproxy.example.com/v1`; must be http(s). Given to each Run as the plain env var `DUDE_LLM_URL`; its host is agents' model egress. See [Agent image contract](#agent-image-contract). |
| `llm.key` | `DUDE_LLM_KEY` | none | orchestrator | That API's key. Given to each Run as a lux secret delivered as the env var `DUDE_LLM_KEY`: never in the spec's env or labels, never stored by lux. **Secret.** |
| `embeddings.url` | `DUDE_EMBEDDINGS_URL` | `llm.url` | orchestrator | An OpenAI-compatible embeddings API, before `/embeddings` (llm-proxy: `https://…/v1`), for a provider other than the agents'. `off`, or neither this nor `llm.url` set, and memory is searched by words alone. |
| `embeddings.key` | `DUDE_EMBEDDINGS_KEY` | `llm.key`, when the embeddings URL is `llm.url` or on its origin | orchestrator | Its key: the deployment's own virtual key, never a person's. `llm.key` is never sent to another origin (scheme, host, port): an explicit `embeddings.url` elsewhere without this key fails startup. With only `llm.url` and no key at all, embeddings are off. **Secret.** |
| `embeddings.model` | `DUDE_EMBEDDINGS_MODEL` | `gemini-embedding-2` | orchestrator | Changing it re-embeds everything in the background; search keeps working by words meanwhile. |
| `embeddings.dimensions` | `DUDE_EMBEDDINGS_DIMENSIONS` | `768` | orchestrator | The index's size: only 768 is accepted, another is a migration. |
| `agent.image` | `DUDE_AGENT_IMAGE` | `localhost/dude-runtime:dev` | orchestrator | Image for agents when a project names none: the operator's own, pinned by digest. |
| `agent.timeout` | `DUDE_AGENT_TIMEOUT` | `4h` | orchestrator | The most running time lux gives a phase Run (its `timeout`, running time only: parked time does not count); past it lux stops it and it fails. The conductor gets none. A next round (a reviewer's, a tester's, a fixer's going on from the last writer) resumes its predecessor's lux Run only while at least half of this, and at least the longest earlier round, is left on it; a resumed round lux stops at the limit anyway is replayed once on a fresh lux Run. A value that is not a Go duration (`4h` and `90m` are) turns the first check off, with a warning at startup. |
| `agent.egress` | `DUDE_AGENT_EGRESS` | none | orchestrator | The operator's floor: hosts (addresses, CIDR ranges, lux wildcards `*.example.com`) every agent Run may reach, under each organisation's and project's own list, which people set on the Network settings page (see [Agent network](#agent-network)). `*` turns egress filtering off for every organisation. `llm.url`'s host and dude's tools are always added, and `mcp.exa.ai` on OpenCode. With nothing listed here, by the organisation or by the project, and no `llm.url`, egress is unrestricted. |
| `agent.nested_containers` | `DUDE_AGENT_NESTED_CONTAINERS` | `false` | orchestrator | The fallback image, `agent.image`, can run containers (rootless Podman or Docker inside the Run). Every Run on it, agents and branch previews alike, asks lux for `sandbox.nestedContainers`, so lux places it only on hosts whose runner offers nested containers: with none, it waits for one, and the Run page says why. The image must carry the engine, and its workload user's subordinate ids must lie within 0–65535 (see [Release archive](#release-archive)). A library image says this per version ("Can run containers", checked when it builds); an image typed by hand never can. |
| `registry.auth` | `DUDE_REGISTRY_AUTH` | `none` | orchestrator | How lux logs in to pull agent images: `none`, `ecr` or `static`. See [Private agent images](#private-agent-images). |
| `registry.host` | `DUDE_REGISTRY` | none | orchestrator | `static` only: the registry host, e.g. `ghcr.io`. |
| `registry.credential` | `DUDE_REGISTRY_CREDENTIAL` | none | orchestrator | `static` only: `user:password` for `registry.host`. **Secret.** |
| `registry.ecr_role_arn` | `DUDE_ECR_ROLE_ARN` | none (host credentials) | orchestrator | `ecr` only: a pull-only IAM role to assume and mint tokens as. See [A pull-only role for ECR](#a-pull-only-role-for-ecr). |
| `tools.listen` | `DUDE_TOOLS_LISTEN` | off | orchestrator | Address the agent tools listen on, e.g. `0.0.0.0:3200`. Unset, agents get no dude tools. |
| `tools.url` | `DUDE_TOOLS_URL` | none | orchestrator | The tools as agents' containers reach them, e.g. `http://10.0.1.5:3200`. Unset, agents get no dude tools. Must not be the lux host or lux's own address: lux never lets a Run reach either. |
| `tools.service` | `DUDE_TOOLS_SERVICE` | `true` | orchestrator | `false` (`off`) for a lux without workload services: the agent is then handed the tool token directly. |
| `tools.key` | `DUDE_TOOLS_KEY` | `orchestrator.token` | orchestrator | Key that derives each Run's tool token. Changing it invalidates live Runs' tokens. **Secret.** |
| `vapid.public_key`, `vapid.private_key` | `DUDE_VAPID_PUBLIC_KEY`, `DUDE_VAPID_PRIVATE_KEY` | made once, kept in `push_config` | orchestrator | Web Push keys. The private key is a **secret**. Changing them invalidates existing browser subscriptions. |
| `vapid.subject` | `DUDE_VAPID_SUBJECT` | `mailto:dude@localhost` | orchestrator | Who push services may contact (`mailto:` or `https:`). |
| `factory.logins` | `DUDE_FACTORY_LOGINS` | none | orchestrator | GitHub logins whose PR comments are the factory's own, and wake no agent. |
| `auth.provider` | `DUDE_AUTH_PROVIDER` | `api_key` | backend | `api_key` or `cloudflare_access` ([README](../README.md)). API keys keep working either way. Access settings below without a provider are refused. |
| `auth.public_url` | `DUDE_AUTH_PUBLIC_URL` | required with Access | both | The https origin people open dude at (no path; a trailing slash is dropped); changes signed in by Access must come from it. Also turns on [commenting on previews](#commenting-on-previews), with any `auth.provider`. |
| `auth.auto_create` | `DUDE_AUTH_AUTO_CREATE` | `true` | backend | Someone Access lets in who is not yet one of the organization's people becomes a member; `false` refuses them. |
| `auth.default_organization` | `DUDE_AUTH_DEFAULT_ORGANIZATION` | required with Access | backend | The slug of an existing organization Access sign-ins belong to; startup fails if none has it. |
| `auth.cloudflare_access.team` | `DUDE_AUTH_CLOUDFLARE_ACCESS_TEAM` | required with Access | backend | The Zero Trust team name (one DNS label). |
| `auth.cloudflare_access.aud` | `DUDE_AUTH_CLOUDFLARE_ACCESS_AUD` | required with Access | backend | The Access application's audience (AUD) tag. |

Also read from the environment only, and not settings: `AWS_PROFILE` and
the other `AWS_*` variables (the orchestrator's AWS default credential chain
with `registry.auth = "ecr"`; the region is always the image's registry's),
and the retired `DUDE_OPENCODE_AUTH`/`DUDE_OPENCODE_CONFIG`, ignored with a
warning. The `dude` CLI inside Run containers is configured by lux per Run.

**Retired settings.** A setting a release removes is still accepted by the
next release, from the file or the environment: it is ignored, and each
process logs `retired: <key>; remove it` (the key or variable, never its
value). The release after refuses it as an unknown key. None is retired
today.

### Moving a deployment to the file

The file can be committed with the deployment (for example in the aiverse
repository) and installed as `/etc/dude/dude.toml`, readable by the service
user only if it holds anything sensitive. Put in it everything that is not a
secret, and keep in the environment files only the secrets and the values
known only at deploy time. The secrets are:

- `database.url` (`DATABASE_URL`: holds the password)
- `orchestrator.token` (`DUDE_ORCHESTRATOR_TOKEN`)
- `lux.api_key` (`LUX_API_KEY`)
- `llm.key` (`DUDE_LLM_KEY`)
- `embeddings.key` (`DUDE_EMBEDDINGS_KEY`)
- `vapid.private_key` (`DUDE_VAPID_PRIVATE_KEY`)
- `tools.key` (`DUDE_TOOLS_KEY`)
- `s3.secret_key` (`DUDE_S3_SECRET_KEY`)
- `registry.credential` (`DUDE_REGISTRY_CREDENTIAL`)

Moving is safe one key at a time: a variable still set wins over the file,
so an existing environment file keeps working unchanged. Remove a variable
only once its key is in the file. Both processes log `configuration file
read` with its path at startup; check it before removing variables.

### dude-orchestrator

At startup the orchestrator logs which variables the embeddings URL and key
came from (`url_from`, `key_from`), never the key.

With `DUDE_EMBEDDINGS_URL` and `DUDE_EMBEDDINGS_KEY` in its environment,
`go test ./internal/memory -run RealEmbedder` checks the real embedder end
to end: a query sharing no word with a memory finds it by meaning.

### Agent image contract

A runtime image must provide `ps` (the `procps` package on Debian). dude
reads a stalled Run's processes with `ps -eo pid,ppid,etime,pcpu,args` in
its container. An image without it still works, but its stall reports
cannot list processes and report that they could not be read.

A repository may define an optional setup script in its repository settings. It is bash text capped at 16 KiB. Every agent Run, and every preview of repositories, is submitted with the same fixed lux `init.script` and a file secret, `dude-setup` at `/home/agent/.dude/setup`, that lists each of its repositories with a script (name, checkout path and script, each base64, one repository a line). lux runs init after repository sync and before the workload, on every start. Each script runs in its own checkout and gets a marker under that checkout's git directory (`dude-setup-done`) only after it succeeds. Scripts run in repository order; a failure stops init and fails the Run with the script's exit code and recent output. lux keeps no secret value, so every resume supplies the list again from the current settings, including any repository the resume adds (an approved repository request, a repository linked to a session): its script runs on that resume, before the workload. A checkout with a marker never runs its script again, whatever the setting says now; one without (its repository got a script while the Run was parked) runs it on the next resume. Runs submitted before this init existed carry no init: a resume declares the secret, and nothing reads it. lux redacts secret values from Run output, matching the list's whole value, so a script printing its own text is not masked. Setup runs `bash -e` behind a 15-minute timeout and clears `GIT_CONFIG_COUNT`, `GIT_CONFIG_KEY_n` and `GIT_CONFIG_VALUE_n` so hook installers configure the repository's own hooks rather than dude's command-scope hook path. The setup API is the repository settings API: `PATCH /v1/repositories/:id` with `{setupScript: string|null}` and a repository response containing `setupScript`; blank text is stored as `null`, values over 16 KiB or containing NUL are a 400. It has the same organisation-admin authorization and `repository.updated` audit event as other repository settings. The web UI is intentionally not implemented yet; its design starts with a mockup.

It should carry dude's commit hook (`images/runtime/git-hooks/dude-hook`,
linked under every client hook's name in `/usr/local/share/dude/git-hooks`,
also the system `core.hooksPath`) and `/usr/local/share/dude/git-config`
(`images/runtime/git-config`, setting `core.hooksPath` to that directory).
The hook adds a `Co-authored-by:` trailer for each person on the task to
every commit, read from `dude git coauthors`, and then runs the hook git
would otherwise have run: the directory a repository's, worktree's or
global `core.hooksPath` names (husky, lefthook), else `.git/hooks`. Every
Run includes the config file in command scope (`include.path` through
`GIT_CONFIG_COUNT`/`KEY`/`VALUE` in its environment), which outranks the
others, so an image must keep both at those paths. git skips a missing
include: without the file, commits carry no co-authors, and the
repository's own hooks still run. A GitHub App's Runs set `GIT_AUTHOR_*`
and `GIT_COMMITTER_*` to the App's bot, over the image's git identity.

It carries the three harnesses a role can run on (Agents › role ›
Harness), each installed system-wide, outside the agent's home volume, with
self-update off. The dev image (`images/runtime/Dockerfile`) pins them:

| Harness | Binary | Version in the dev image | lux adapter |
| --- | --- | --- | --- |
| OpenCode | `opencode` | 1.18.32 (`OPENCODE_VERSION`, the same as the dude layer) | `opencode` |
| Claude Code | `claude` | 2.1.207 (`CLAUDE_CODE_VERSION`) | `claude-code` |
| Codex | `codex` | 0.144.1 (`CODEX_VERSION`) | `codex` |

dude gives every real agent Run on OpenCode these, and nothing else about
its model:

- `DUDE_LLM_URL` (plain env) and `DUDE_LLM_KEY` (a lux env secret), from the
  orchestrator's variables of the same names;
- `OPENCODE_CONFIG_CONTENT`, the Run's model and its tier's settings as
  inline OpenCode config. The model is the one the role's tier requests,
  declared under the provider its name goes through (`claude-*`:
  `llm-anthropic`; anything else: `llm-openai`), with the tier's effort as
  model options and its headers as model headers, e.g.
  `{"model":"llm-anthropic/claude-opus-5-5","provider":{"llm-anthropic":{"models":{"claude-opus-5-5":{"options":{"effort":"high","thinking":{"display":"summarized","type":"adaptive"}}}}}}}`
  (`phases.openCodeConfig`; the mapping per provider is in
  [`design/model-tiers.md`](design/model-tiers.md)). OpenCode deep-merges it
  over its file config, so a model the file declares keeps its `limit` and
  `reasoning`;
- `OPENCODE_DISABLE_MODELS_FETCH=1`: OpenCode otherwise fetches
  `models.opencode.ai` at start, which egress refuses and which nothing
  needs, since the image's file and the Run's inline config declare every
  model the Run uses.

Both OpenCode generations are supported on the same `opencode` adapter
(lux v0.1.65 asks the CLI's `--version` and passes `--port`/`--hostname`
only below 2). What dude records is the same either way: tool names are
1.x's (2.x's `shell` is `bash`, `subagent` is `task`), and a subagent is a
child of the call that started it (`agent.child.*`, `runs.children`).
1.x says its children through lux's `opencode.*` records from its event
bus; 2.x through ACP (`acp.opencode/session/child_update`), and its
subagents always run in the background: the call returns at once, the
child ends on its own status, and when it ends after the turn, OpenCode
wakes the Run's session itself (no busy, no turn end). dude holds the
turn's end while a 2.x child runs, and until the Run's agent has then been
quiet for a minute (`phases.oc2SettleQuiet`). On 2.x a child's model,
cost, tokens and compactions are not reported, and are left out; a steer
has no read receipt (lux's `receipt: false`).

Provider definitions are not secret and belong to the image. An agent image
sets `OPENCODE_CONFIG` to a config file baked into it whose providers read
the URL and key from the environment. The dev image
(`images/runtime/opencode.json`) and the production image define the same
two providers, `llm-anthropic` (`@ai-sdk/anthropic`, the Messages API) and
`llm-openai` (`@ai-sdk/openai`, the Responses API); dude writes every Run's
model under one of them:

```json
{
  "$schema": "https://opencode.ai/config.json",
  "autoupdate": false,
  "provider": {
    "llm-anthropic": {
      "npm": "@ai-sdk/anthropic",
      "options": { "baseURL": "{env:DUDE_LLM_URL}", "apiKey": "{env:DUDE_LLM_KEY}" },
      "models": { "claude-sonnet-5": { "name": "Claude Sonnet 5", "attachment": true,
        "modalities": { "input": ["text", "image"], "output": ["text"] } } }
    },
    "llm-openai": {
      "npm": "@ai-sdk/openai",
      "options": { "baseURL": "{env:DUDE_LLM_URL}", "apiKey": "{env:DUDE_LLM_KEY}" },
      "models": { "gpt-5.6-sol": { "name": "GPT 5.6 Sol", "attachment": true,
        "modalities": { "input": ["text", "image"], "output": ["text"] } } }
    }
  }
}
```

`llm-openai` must be `@ai-sdk/openai`, not `@ai-sdk/openai-compatible`: the
proxy passes reasoning summaries through its `/v1/responses` and drops them
from Chat Completions, so with the compatible provider a GPT agent's
thoughts never reach the chat. Both packages are bundled into the OpenCode
binary (`createOpenAI` is in its own chunk), so OpenCode loads them with no
npm fetch: a Run's egress needs only the LLM's host.

Every model must declare `"attachment": true` and
`"modalities": {"input": ["text", "image"], "output": ["text"]}`. OpenCode
does not know a custom provider's models, and without both keys it treats
one as text only: the images people send with a steer, an answer or a
task's prompt reach the agent, and the model answers "This model does not
support image input". A custom or production image must declare them for
each model it defines; the dev catalog's are checked by
`apps/control-plane/test/runtime-image.test.ts`.

The file must not live in `/etc/opencode/`: on Linux that is OpenCode's
managed config directory, merged above `OPENCODE_CONFIG_CONTENT`, so anything
it sets would override each Run's model and its tier's settings. Both images use
`/usr/local/share/dude/opencode.json`.

A role names a model tier, and a tier the model dude requests, as the proxy
names it (no provider prefix, whitespace or slash; at most 200 characters):
see [`design/model-tiers.md`](design/model-tiers.md). The model need not be in
the image's file: dude declares it in each Run's inline config, so any name
the proxy serves works without an image change. One the file does declare
keeps the `limit` and `reasoning` it gives it; one it does not gets
OpenCode's defaults — no context limit (so no automatic compaction) and
32000 output tokens a request (observed on OpenCode 1.18.34). Declare a
model in the file when it needs a known context window.

The only names that are not the proxy's are the test harness models
`fake/scripted`, `fake/hang`, `fake/tools`, `fake/request`, `fake/wait`,
`fake/live`, and `fake/ask`, implemented by `orchestrator/internal/fakeagent`.
These are deterministic test/demo agents, not production image providers;
arbitrary `fake/<model>` values are not accepted.

#### Claude Code and Codex

A role on **Claude Code** (lux adapter `claude-code`) runs

    claude --model <model> --permission-mode bypassPermissions --thinking-display summarized --settings '{"skipWebFetchPreflight":true}' [--effort <e> | --thinking disabled] [<args>…]

with `ANTHROPIC_BASE_URL` (`llm.url` without its `/v1`, which Claude Code
adds), `ANTHROPIC_API_KEY` (a lux env secret, the `llm.key`),
`CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1`, `DISABLE_AUTOUPDATER=1`,
`CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1`, and the tier's headers as
`ANTHROPIC_CUSTOM_HEADERS` (`Name: value` lines). `--thinking-display
summarized` is a flag Claude Code does not list: without it thinking comes
back with empty text, and no setting or variable does the same. Effort
`none` turns thinking off; no effort sends no `--effort`.
`skipWebFetchPreflight` (every role) stops Claude Code asking
`api.anthropic.com/api/web/domain_info?domain=<host>` before each WebFetch:
the Run's egress refuses that host, so every fetch failed with "Unable to
verify if domain … is safe to fetch" (the message names claude.ai, which is
never contacted), and allowing it would send Anthropic every host an agent
reads. The fetch itself still needs the page's host in the Run's network
(see [Agent network](#agent-network)).

A role on **Codex** (lux adapter `codex`) runs Codex on a provider of its
own, `dude`: the proxy's Responses API (`wire_api = "responses"`, the only
one the proxy passes reasoning summaries on) at `llm.url`, keyed by
`OPENAI_API_KEY` (a lux env secret; lux also writes Codex's `auth.json`
from it), with the tier's headers as the provider's `http_headers`,
`approval_policy = "never"`, `sandbox_mode = "danger-full-access"` (the
container is the sandbox), `model_reasoning_summary = "auto"`,
`model_supports_reasoning_summaries = true` (Codex does not know the
proxy's model names, and otherwise sends no reasoning) and
`model_reasoning_effort` unless the effort is `none` or unset, and
`web_search = "live"` (see [Agent network](#agent-network)). These are
both `-c` overrides on the command and a `$HOME/.codex/config.toml` file
secret (`CODEX_CONFIG`): Codex 0.144 drops every `-c` given before
`app-server` once one follows it, and lux's adapter adds its MCP servers
there.

Both keep their session under the agent's home (`~/.claude`, `~/.codex`),
which is a state volume, as lux requires. A tier's `options` are OpenCode
model options; on Claude Code and Codex only `{"args": ["…"]}` is used, and
any other key is logged as ignored. What the args do differs:

- **Claude Code** appends them to its command as given (lux adds only plain
  flags after them), except `--settings`: Claude Code keeps only the last
  one, so a tier's `--settings <json>` (or `--settings=<json>`) is merged
  into dude's, later keys winning, with `skipWebFetchPreflight` true
  whatever it says. A `--settings` that is not an inline JSON object (a
  file path) is dropped and logged.
- **Codex** takes only its config overrides, `-c key=value` (or
  `--config key=value`), and writes each as a line of `config.toml`,
  replacing dude's own line for that key or adding one. The value is JSON (a
  string, number, boolean or a list of those) or a bare word, taken as a
  string. Every other argument is dropped and logged, as is an override of a
  key inside or above one dude sets as a table (`model_providers.dude`), and
  of `web_search` on a Run that may reach any host, where it stays live.
  They cannot go on the command: lux adds its MCP servers as `-c` after
  `app-server`, and Codex 0.144 then ignores everything given before the
  subcommand, `-m` included.

A tier's header values hold no DEL character, which HTTP does not allow and
TOML does not allow raw.

Any harness takes any tier's model, and the LLM proxy translates. The
scripted `fake/*` models play a role on Claude Code or Codex with lux-fake
speaking that harness's protocol.

`scripts/real_harnesses.py` runs the real `claude` and `codex` with exactly
the command, env and secrets dude builds, on a read-only question in this
repository, and shows what dude's translator makes of their output.

### Upgrading from DUDE_OPENCODE_*

Earlier versions shipped OpenCode's `auth.json` and `opencode.json` into each
Run as the secrets `opencode_auth` and `opencode_config`
(`DUDE_OPENCODE_AUTH`, `DUDE_OPENCODE_CONFIG`, now ignored with a warning).

- Runs parked or paused before the upgrade cannot resume after it: lux holds
  refs to `opencode_auth` and `opencode_config`, answers 422
  `secrets_required` when they are not supplied, and the Run fails. Finish or
  cancel parked real-model Runs before upgrading, or accept that they fail.
- Role models are tiers since migration 069, which made each organization's
  tiers from the models its roles named (see
  [`design/model-tiers.md`](design/model-tiers.md), "Upgrade").
- A Run keeps the URL, model and tier settings it started with (lux keeps
  the spec's env); only the key is supplied again on each resume.
- Since migration 099 a role has no effort of its own: its tier's is sent.
  The migration deletes `effort` from every role config; tiers there before
  keep the model's default until an admin sets one in Models.

### dude-backend

On EC2, set `DUDE_S3_BUCKET` and `DUDE_S3_REGION`, grant the instance role
`s3:PutObject`, `s3:GetObject` and `s3:DeleteObject` on the bucket's objects
only (`arn:aws:s3:::<bucket>/*`), and leave both `DUDE_S3_*KEY` variables
unset.

The instance role is the instance's, not the backend's: every process on the
host that can reach the metadata service — the orchestrator, anything else
running there — gets the same bucket permissions. Keep the bucket's public
access blocked, and never give agent or runner containers access to the
host's metadata service. If the backend needs permissions no
other process on the host may have, run it on its own instance with its own
role.

Set the instance's metadata options to `HttpTokens=required`, so no process
on the host can use IMDSv1; the backend uses IMDSv2 only. Production runs the
backend directly on the host, where the default hop limit of 1 is enough. A
backend in a container needs a metadata hop limit of at least 2 and a route
to `169.254.169.254`, or explicit keys.

Credentials are refreshed from five minutes before expiry, at most once every
30 seconds. A failed refresh is retried after 5 seconds, doubling to at most
60 seconds; meanwhile the current credential is used until 60 seconds before
it expires. When the metadata service is unreachable or denies access beyond
that, uploads and image reads fail (500), deletes of replaced images are
best-effort and leave the old object behind, and `/health` stays green: it
checks only the database. Storage errors are logged as the operation, HTTP
status and a metadata error code or a known S3 error code only; never an
object key, which holds the random token that authorizes serving the image.
`AWS_EC2_METADATA_SERVICE_ENDPOINT` overrides the metadata address for local
tests only; do not point it at an untrusted server.

Photos and project images are small (the browser uploads a 160 px square, at
most 512 KB is accepted), written once under a new key per upload, and served
back through the backend under a token, so the bucket needs no public access
and no CORS. The backend needs `s3:PutObject`, `s3:GetObject` and
`s3:DeleteObject` on it; a replaced image's object is deleted.

Images people send agents are the other files it stores, under
`attachments/<org>/<task>/`: each is the original (at most 10 MB) and the
variant the agent is sent (the browser scales it to at most 2000 px and
4.5 MiB). Only the organisation's members can read them, through the
backend. The backend's one background loop deletes uploads never sent after
24 hours, except a comment's picture
([Commenting on previews](#commenting-on-previews)), and the objects of
every attachment row that is gone — removed, swept,
or with its task (`ON DELETE CASCADE`); a delete storage refuses is retried on
the next pass, every 10 minutes. An image a brainstorm's card files onto a
task is a second row on the same objects, so an object is deleted only once
no row names it. The orchestrator reads the delivered
variant to give it to lux, so it needs `s3:GetObject` on the bucket too.

With `DUDE_WEB_DIR` set, GET and HEAD requests that match no API route and
are outside `/v1` and `/health` are served from the directory, and unknown
paths get `index.html`. Files under `/assets/` are cached for a year;
everything else is revalidated. `/feedback/overlay.js` is one of them,
served to anyone; see [Commenting on previews](#commenting-on-previews).

### dude-migrate

| Variable | Default | |
| --- | --- | --- |
| `DATABASE_URL` | required | Postgres, as the owner. **Secret.** |

### Stored in the database, not configured

Organizations' GitHub credentials, GitHub App OAuth client secrets, people's
GitHub App user access and refresh tokens, and webhook secrets (entered
through the API, stored in plaintext today under row-level security), people's
API keys (hashed), and the VAPID keys when they are not configured.

For App pull requests as the task owner, register
`<auth.public_url>/v1/me/github/callback` as the App callback, configure its
Client ID and client secret, and enable expiring user authorization tokens.
GitHub delivers `github_app_authorization` to the App automatically. The
callback requires the same logged-in person who started the connection.

## Health

`GET /health` on the backend, and on the orchestrator's internal API,
answers 200 `{"status":"ok"}` when it can reach the database, 503
otherwise. The orchestrator logs to stderr (`log/slog` text); a loop that
fails logs `loop failed` and keeps running.

## Agent instructions

Every agent Run starts in `/workspace` with an instruction file,
`/workspace/AGENTS.md`, and `/workspace/CLAUDE.md` containing `@AGENTS.md`,
written by the Run's `init.script` before the agent starts, on every
placement. The file is assembled once, at submit, from dude's charter and
role text and the saved prompt versions the Run records; lux keeps the spec,
so a move, host loss or resume writes the same file, and only a new Run sees
a changed saved prompt. It is not a secret and is not redacted. The first
message carries only the task and this Run's data. Sources and the
saved-prompt rules: `orchestrator/internal/delivery/agents/README.md`.
