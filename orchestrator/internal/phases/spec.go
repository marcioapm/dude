package phases

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/marciomartins/dude/orchestrator/internal/capabilities"
	"github.com/marciomartins/dude/orchestrator/internal/config"
	"github.com/marciomartins/dude/orchestrator/internal/delivery"
	"github.com/marciomartins/dude/orchestrator/internal/fakeagent"
	"github.com/marciomartins/dude/orchestrator/internal/forge"
	"github.com/marciomartins/dude/orchestrator/internal/llm"
	"github.com/marciomartins/dude/orchestrator/internal/lux"
)

// gitTokenSecret is the secret holding the forge token lux clones and
// pushes a Run's repositories with.
const gitTokenSecret = "GIT_TOKEN"

// AgentConfig is how the orchestrator gives agents their model access.
//
// Every OpenCode Run gets the same two things: the LLM API's base URL, as plain
// env, and its key, as a lux env secret (never stored by lux, supplied again
// on every resume). The agent image defines the providers that read them.
type AgentConfig struct {
	// DUDE_LLM_URL: the LLM API's base URL, before the API path
	// (https://…/v1). Its host is agents' model egress.
	LLMURL string
	// DUDE_LLM_KEY: the LLM API's key.
	LLMKey string
	// Image used when a project names none.
	DefaultImage string
	// The operator's override of the dude layer library images are
	// finished with (DUDE_LAYER_IMAGE); "" for the one dude-image-builder
	// made current (images.CurrentLayer).
	Layer string
	// The operator's floor (agent.egress): what every agent may reach,
	// under its organisation's and project's lists. "*" turns egress
	// filtering off for every Run.
	Egress []string
	// DefaultImage can run containers (DUDE_AGENT_NESTED_CONTAINERS): a Run
	// on it, agent or preview, asks lux for nested containers. A library
	// image says so per version instead (images.Site.Containers).
	NestedContainers bool
	// The most running time lux gives a phase Run (DUDE_AGENT_TIMEOUT,
	// DefaultTimeout when unset): past it, lux stops the Run and it fails.
	// lux counts only time spent running, so a parked Run is not timed.
	Timeout string
	// Where agents reach dude's own tools (agenttools), as they see it; ""
	// gives them none. Must not be the lux host or lux's own address: lux
	// never lets a Run reach either.
	ToolsURL string
	// Signs Runs' tokens for the tools (agenttools.RunToken).
	ToolsKey []byte
	// The scripted agent needs nothing but the tools: restrict to them.
	toolsOnly bool
	// lux serves the tools as a local service in the container, for the dude
	// CLI (workload.services, lux 006bf42 and later). On by default; set
	// DUDE_TOOLS_SERVICE=off for a lux without it.
	ToolsService bool
}

// DefaultTimeout is a phase Run's hard limit when none is configured.
const DefaultTimeout = "4h"

// TimeLimit is the Timeout every phase Run is submitted with, as a
// duration; zero when it is not a Go duration.
func (c AgentConfig) TimeLimit() time.Duration {
	d, _ := time.ParseDuration(cmp.Or(c.Timeout, DefaultTimeout))
	return d
}

// LoadAgentConfig reads the agent configuration from the resolved settings.
func LoadAgentConfig(cfg *config.Config) (AgentConfig, error) {
	c := AgentConfig{
		LLMURL:       cfg.String("DUDE_LLM_URL"),
		LLMKey:       cfg.String("DUDE_LLM_KEY"),
		DefaultImage: cfg.String("DUDE_AGENT_IMAGE"),
		Layer:        cfg.String("DUDE_LAYER_IMAGE"),
		Timeout:      cfg.String("DUDE_AGENT_TIMEOUT"),
		ToolsURL:     cfg.String("DUDE_TOOLS_URL"),
		ToolsService: cfg.Bool("DUDE_TOOLS_SERVICE"),
		ToolsKey:     []byte(cfg.String("DUDE_TOOLS_KEY")),
		Egress:       slices.Clone(cfg.List("DUDE_AGENT_EGRESS")),

		NestedContainers: cfg.Bool("DUDE_AGENT_NESTED_CONTAINERS"),
	}
	if len(c.ToolsKey) == 0 {
		c.ToolsKey = []byte(cfg.String("DUDE_ORCHESTRATOR_TOKEN"))
	}
	if c.LLMURL != "" {
		if err := ValidateHTTPURL(c.LLMURL); err != nil {
			return c, fmt.Errorf("%s: %w", cfg.Label("DUDE_LLM_URL"), err)
		}
	}
	// Refused here, not left out of a Run: with no model's host, a floor
	// left empty would make every Run unrestricted.
	for i, e := range c.Egress {
		c.Egress[i] = strings.ToLower(e)
		if _, ok := lux.ParseEgressRule(c.Egress[i]); e != "*" && !ok {
			return c, fmt.Errorf("%s: %q: not a hostname, address, range or *.<domain> lux takes", cfg.Label("DUDE_AGENT_EGRESS"), e)
		}
	}
	return c, nil
}

// ValidateHTTPURL accepts an http or https URL with a host and no
// credentials in it.
func ValidateHTTPURL(raw string) error {
	// Errors name the scheme and host at most: the value may hold a secret.
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return errors.New("not a URL")
	case u.User != nil:
		return errors.New("the URL must not carry credentials")
	case (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "":
		return fmt.Errorf("need an http or https URL with a host, not scheme %q host %q", u.Scheme, u.Host)
	}
	return nil
}

// Where things live inside the container.
const (
	workspaceDir = "/workspace"
	agentHome    = "/home/agent"
)

// specInput is everything a phase Run's spec is built from.
type specInput struct {
	RunID, OrganizationID, TaskID, Phase, Role string
	// A session's agent: its session, in place of a task.
	SessionID string
	Image     string
	// Image can run containers: lux places the Run only on a host that
	// allows them.
	NestedContainers bool
	// The model the Run's tier requests, as the proxy names it, and the
	// tier's name (recorded on the Run and as a label).
	Model, ModelTier string
	// The tier's reasoning effort, "" for the model's own, and its extra
	// model options (OpenCode's; for another harness, its args) and
	// request headers.
	Effort  string
	Options map[string]any
	Headers map[string]string
	// The role's harness (delivery.Harness*); "" is OpenCode.
	Harness string
	Prompt  string
	// The Run's instruction file (delivery.Instructions), written into
	// /workspace by its init script on every placement; "" writes none.
	Instructions string
	// Render the immutable context from the final submitted network, not settings.
	NetworkContext bool
	// A fix Run's failing checks' job logs, as checkLogsInit writes them
	// into /workspace/.dude/checks after the instruction file; "" for none.
	CheckLogs string
	// Every repository the task names, each at the commit this phase
	// starts from.
	Repos []specRepo
	// No setup scripts: no SetupSpec, no manifest (setupFor).
	NoSetup    bool
	PushBranch string
	// A review limited to a range: why (delivery.RangeSimplify…), carried
	// as the label dude.review_range; "" for the whole branch.
	ReviewOf string
	// The forge token lux clones and pushes with (gitTokenSecret), and, by
	// spec name, a repository's own where it differs: a GitHub App's token
	// is its installation's, one per repository owner.
	ForgeToken string
	RepoTokens map[string]string
	// Who the agent's commits are by: a GitHub App's bot. nil keeps the
	// image's own git identity (a PAT's Run).
	Bot *forge.BotIdentity
	// The Run's token for dude's tools; "" gives it none.
	ToolsToken string
	// The login for Image's registry; nil when it needs none.
	Registry *RegistryLogin
	// The machine it runs on; nil leaves lux's default size and pool.
	Machine *delivery.Machine
	// What it may reach besides the operator's floor (RunEgress).
	Egress []string
	// Any host, whatever Egress and the operator's floor say: a brainstorm
	// whose network is unrestricted (Syncer.brainstormAnywhere), from
	// brainstorm_anywhere or "*" in either list.
	Anywhere bool
	// The Run's capabilities (capabilities.Resolve): which of its harness's
	// native tools (web search, web fetch) it has. nil: its role's defaults.
	Grants *capabilities.Grants
}

// native says the Run's capabilities grant the harness-native tool name
// (capabilities.NativeWebSearch, NativeWebFetch).
func (in specInput) native(name string) bool {
	if in.Grants == nil {
		return capabilities.Default(in.Role).Native(name)
	}
	return in.Grants.Native(name)
}

// MachineSpec puts a machine size on a lux spec: its resources, memory and
// disk in bytes, and its pool by lux's id when it names one (none is the
// tenant's default pool in lux). A nil machine leaves lux's defaults.
func MachineSpec(m *delivery.Machine, spec *lux.Spec) {
	if m == nil {
		return
	}
	spec.Resources = &lux.Resources{CPUs: m.CPUs, Memory: m.MemoryMiB << 20, Disk: m.DiskGiB << 30}
	if m.PoolID != nil && *m.PoolID != "" {
		spec.Placement = &lux.PlacementSpec{PoolID: *m.PoolID}
	}
}

// NamePool records on m its pool's name in lux now, for runs.machine, so the
// Run's history says where it ran after the pool is renamed. Best effort: a
// pool lux does not list, or lux not answering, leaves it unnamed, and the
// submit that follows is what decides.
func NamePool(ctx context.Context, c lux.Client, m *delivery.Machine) {
	if m == nil || m.PoolID == nil {
		return
	}
	pools, err := c.Pools(ctx)
	if err != nil {
		return
	}
	for _, p := range pools {
		if p.ID == *m.PoolID {
			name := p.Name
			m.Pool = &name
			return
		}
	}
}

// machineLine is the prompt's paragraph on the agent's machine and the
// sizes it may move to, filtered as list_machine_sizes filters them (no
// Run in lux yet: its image's platforms filter nothing). "" without dude's
// tools, or without a machine.
func (s *Syncer) machineLine(ctx context.Context, m *delivery.Machine, sizes delivery.Sizes, org string, cli bool) string {
	if m == nil || s.Agent.ToolsURL == "" {
		return ""
	}
	// Unread, the pools filter nothing and are not named.
	pools, _ := delivery.LoadPools(ctx, s.Lux)
	return sizes.Choices(*m, org, pools, lux.Run{}).Line(cli)
}

// PoolGone is the reason a Run fails when lux refuses its size's pool as
// unknown (422 unknown_pool): the pool was deleted after the size named it.
// "" for any other error, or with no machine (only a machine places a Run).
func PoolGone(err error, m *delivery.Machine) string {
	if m == nil {
		return ""
	}
	le, ok := lux.AsError(err)
	if !ok || le.Code != lux.CodeUnknownPool {
		return ""
	}
	return fmt.Sprintf("Its machine size, %s, runs in a lux pool that no longer exists. Give %s another pool in Machines.", m.Name, m.Name)
}

type specRepo struct {
	Name, URL, Ref string
	// Cloned for context only: never pushed.
	ReadOnly bool
	// Where it is checked out; "" is RepoPath(Name).
	Path string
	// Its setup script, run once per checkout before the agent (SetupInit).
	Setup string
	// Branches lux syncs into the checkout from others (syncedBranches):
	// the final diff is against what of them the Run merged, too.
	Synced []string
}

func (r specRepo) path() string {
	if r.Path != "" {
		return r.Path
	}
	return RepoPath(r.Name)
}

// repoRefs is where each repository starts, by its name in the spec (what
// lux reports the checkout as, and what a live read of the diff names).
func repoRefs(repos []specRepo) map[string]string {
	refs := make(map[string]string, len(repos))
	for _, r := range repos {
		refs[lux.SpecName(r.Name)] = r.Ref
	}
	return refs
}

// noSetup says a brainstorm's Run (its agent, or a child it started) runs
// no repository setup script: it reads, asks and proposes, and never
// builds or tests. Only a new submission drops it: a Run lux holds whose
// stored spec declares the manifest (submitted before) keeps being given
// it, as every resume must give each declared secret.
func noSetup(stored *lux.StoredSpec) bool {
	return stored == nil || !DeclaresSetup(*stored)
}

// repoSetups are the repositories' setup scripts, in the spec's order.
func repoSetups(repos []specRepo) []Setup {
	out := make([]Setup, 0, len(repos))
	for _, r := range repos {
		out = append(out, Setup{Name: lux.SpecName(r.Name), Path: r.path(), Script: r.Setup})
	}
	return out
}

// repositoriesBySpecName maps lux's reported names back to dude's repositories.
func repositoriesBySpecName(repos []delivery.Repository) map[string]delivery.Repository {
	byName := make(map[string]delivery.Repository, len(repos))
	for _, repo := range repos {
		byName[lux.SpecName(repo.Name)] = repo
	}
	return byName
}

// RepoPath is where a repository is checked out in the container, given
// its name or its name in the spec (lux.SpecName leaves that as it is): a
// name lux would refuse is checked out under the one the spec gives it.
func RepoPath(name string) string { return workspaceDir + "/repos/" + lux.SpecName(name) }

// Which coding agent runs a phase, as recorded on the Run: what the chat
// labels it with, and what dude's translation of its output assumes.
const (
	harnessOpenCode = "opencode"
	harnessScripted = "scripted"
)

// buildSpec turns a phase Run into a lux RunSpec.
//
// Everything that decides behaviour is here and nowhere in lux: which image,
// which model, what the agent is told, which commit it starts from and where
// its work is pushed.
func buildSpec(c AgentConfig, in specInput) lux.Spec {
	// What it is: its phase, or for a task's conductor (no phase) its role.
	step := in.Phase
	if step == "" {
		step = in.Role
	}
	owner := in.TaskID
	if owner == "" {
		owner = in.SessionID
	}
	spec := lux.Spec{
		Name: fmt.Sprintf("%s %s", step, owner),
		Labels: map[string]string{
			lux.AppLabel: lux.App, "dude.org": in.OrganizationID, "dude.task": in.TaskID,
			"dude.run": in.RunID, "dude.phase": step, "dude.role": in.Role,
			"dude.harness": harnessOpenCode, "dude.model": in.Model,
		},
		Image: lux.Image{Ref: in.Image},
		Workload: lux.Workload{
			Adapter: "opencode",
			Prompt:  in.Prompt,
			// Where its instruction file is (instructionsInit), whatever
			// it checks out: the first message names each repository.
			Workdir: workspaceDir,
			// On every stop lux can see coming, the checkout's final diff
			// (livediff.go). A session's agent changes nothing: none.
			BeforeStop: beforeStop(repoRefs(in.Repos)),
		},
		Volumes: []lux.Volume{
			// The checkout, and the agent's session transcript: the two
			// things a resume on another host needs.
			{Name: "workspace", Path: workspaceDir, Kind: "state"},
			{Name: "home", Path: agentHome, Kind: "state"},
		},
		Timeout: cmp.Or(c.Timeout, DefaultTimeout),
	}
	// The conductor parks while idle, and its running time adds up across
	// the whole task: the hard limit is for phase Runs only.
	if in.Phase == "" {
		spec.Timeout = ""
	}
	if in.SessionID != "" {
		delete(spec.Labels, "dude.task")
		spec.Labels["dude.session"] = in.SessionID
		spec.Workload.BeforeStop = nil
	}
	if in.Effort != "" {
		spec.Labels["dude.effort"] = in.Effort
	}
	if in.ReviewOf != "" {
		spec.Labels["dude.review_range"] = in.ReviewOf
	}
	if in.ModelTier != "" {
		spec.Labels["dude.model_tier"] = in.ModelTier
	}
	in.Registry.Apply(&spec)
	MachineSpec(in.Machine, &spec)
	if len(in.Repos) > 0 || in.PushBranch != "" {
		spec.Git = &lux.Git{}
		secrets := credentialSecrets(in)
		for _, r := range in.Repos {
			// lux takes only some names (lux.NameRe); everything lux reports
			// back — checkouts, clones, pushes, syncs — carries this one.
			repo := lux.Repository{Name: lux.SpecName(r.Name), URL: r.URL, Ref: r.Ref, Path: r.path()}
			// Used by lux to clone and push; never placed in the container.
			// Declared as a secret only with a repository that uses it:
			// one declared with none would be the workload's, and lux
			// would refuse it as the credential of one added later.
			repo.Credential = secrets.name[repo.Name]
			if r.ReadOnly {
				repo.Push = new(bool)
			}
			spec.Git.Repositories = append(spec.Git.Repositories, repo)
		}
		if in.PushBranch != "" {
			spec.Git.Push = &lux.Push{Branch: in.PushBranch}
		}
		for _, sec := range secrets.list {
			if slices.ContainsFunc(spec.Git.Repositories, func(r lux.Repository) bool { return r.Credential == sec.Name }) {
				spec.Secrets = append(spec.Secrets, sec)
			}
		}
		if len(in.Repos) > 0 && !in.NoSetup {
			SetupSpec(&spec, repoSetups(in.Repos))
		}
	}
	if c.ToolsURL != "" && in.ToolsToken != "" {
		// dude's own tools, as this Run. lux serves them inside the container
		// — a socket for the dude CLI, loopback for the agent's MCP client —
		// and adds the Run's token on the way out: nothing in the container
		// ever holds it (lux d73b38c). DUDE_TOOLS_SERVICE=off, for a lux
		// without services, falls back to handing the header to the harness.
		auth := []lux.Header{{Name: "Authorization", Secret: "DUDE_TOOLS_AUTH"}}
		if c.ToolsService {
			spec.Workload.Services = []lux.Service{{Name: "dude", URL: c.ToolsURL, Headers: auth, Loopback: true}}
			spec.Workload.MCPServers = []lux.Service{{Name: "dude", Service: "dude"}}
		} else {
			spec.Workload.MCPServers = []lux.Service{{Name: "dude", URL: c.ToolsURL, Headers: auth}}
		}
		spec.Secrets = append(spec.Secrets, lux.Secret{Name: "DUDE_TOOLS_AUTH", Value: "Bearer " + in.ToolsToken})
	}

	// Before the scripted agent returns: the contract suite runs it on a
	// real lux, which must place it like the agent it stands in for.
	if in.NestedContainers {
		spec.Sandbox = &lux.Sandbox{NestedContainers: true}
	}

	// The scripted agent, for tests: lux-fake following the script
	// fakeagent writes for this phase, speaking ACP — or, for a role on
	// Claude Code or Codex, that harness's protocol, which lux-fake speaks
	// when its adapter runs it. The model is a label too, so a stand-in for
	// lux can play the same agent without parsing the script.
	if fakeagent.Is(in.Model) {
		spec.Labels["dude.harness"] = harnessScripted
		spec.Workload.Adapter = "acp"
		// lux-fake's scripts name files relative to the one repository it
		// works in, and reads no instruction file: it starts there.
		if len(in.Repos) == 1 {
			spec.Workload.Workdir = in.Repos[0].path()
		}
		if in.Harness == delivery.HarnessClaudeCode || in.Harness == delivery.HarnessCodex {
			spec.Labels["dude.harness"] = in.Harness
			spec.Workload.Adapter = in.Harness
		} else if fakeagent.Subagents(in.Model) {
			// lux relays a 1.x child session only from OpenCode's bus,
			// which its opencode adapter starts (--port) and its acp
			// adapter does not. (2.x has no --port and no bus: its children
			// come over ACP, translate_opencode2.go.)
			spec.Workload.Adapter = harnessOpenCode
		}
		spec.Workload.Command = []string{"lux-fake"}
		if fakeagent.Subagents(in.Model) && spec.Workload.Adapter == harnessOpenCode {
			// lux adds OpenCode's --port only to a command that says acp,
			// and only when the CLI's --version is below 2 (lux v0.1.65's
			// version switch: 2.x refuses --port and runs its own server).
			spec.Workload.Command = []string{"lux-fake", "acp"}
		}
		spec.Workload.Prompt = fakeagent.Script(step, in.Model, in.RunID)
		// A scripted fixer carries out "tool: NAME {json}" lines its feedback
		// names, as a conductor does in Chat: how a test drives its tool calls.
		if in.Phase == "fix" {
			if strings.Contains(in.Prompt, "Base integration:") {
				spec.Labels["dude.integration"] = "true"
				spec.Labels["dude.integration.prompt"] = in.Prompt
				// A real lux runs lux-fake: the same integration, as a script.
				spec.Workload.Prompt = fakeagent.IntegrationScript(in.Prompt, RepoPath(fakeagent.IntegrationRepo(in.Prompt)))
			}
			if calls := fakeagent.ConductorCalls(in.Prompt); len(calls) > 0 {
				raw, _ := json.Marshal(calls)
				spec.Labels[fakeagent.CallsLabel] = string(raw)
			}
		}
		if in.Phase == delivery.PhaseTest {
			// The fake lux plays the tester from labels, not the script.
			criteria := fakeagent.Criteria(in.Prompt)
			spec.Workload.Prompt = fakeagent.TesterScript(in.Model, criteria)
			spec.Labels["dude.criteria"] = strconv.Itoa(criteria)
		}
		// A scripted verifier runs the brief's commands (the fake lux only).
		if commands, ok := fakeagent.VerifyCommands(in.Prompt); ok {
			raw, _ := json.Marshal(commands)
			spec.Labels[fakeagent.VerifyLabel] = string(raw)
		}
		if in.Phase == "" && (in.Role == fakeagent.Conductor || in.Role == fakeagent.Brainstorm) {
			spec.Workload.Prompt = fakeagent.ConductorScriptFor(in.Prompt, in.Model)
			if in.Model == fakeagent.DefaultsModel && fakeagent.Briefed(in.Prompt) {
				spec.Labels[fakeagent.QuietLabel] = "true"
			}
		}
		// An automation's scripted agent calls the tools its prompt names:
		// the fake lux from the label, a real lux's lux-fake from the script.
		if in.Phase == "automation" {
			spec.Workload.Prompt = fakeagent.AutomationScript(in.Prompt)
			if calls := fakeagent.ConductorCalls(in.Prompt); len(calls) > 0 {
				raw, _ := json.Marshal(calls)
				spec.Labels[fakeagent.CallsLabel] = string(raw)
			}
		}
		if in.Anywhere || len(spec.Workload.MCPServers) > 0 || len(in.Egress) > 0 {
			// Its tools must be reachable, and what it stands in for may
			// reach; it needs no model.
			spec.Network = runNetwork(AgentConfig{ToolsURL: c.ToolsURL, Egress: c.Egress, toolsOnly: true}, in)
		}
		spec.Env = map[string]string{}
		workloadGitConfig(spec.Env)
		commitIdentity(&spec, in.Bot)
		return spec
	}

	spec.Env = maps.Clone(colourEnv)
	workloadGitConfig(spec.Env)
	switch in.Harness {
	case delivery.HarnessClaudeCode:
		claudeCodeWorkload(c, in, &spec)
	case delivery.HarnessCodex:
		codexWorkload(c, in, &spec)
	default:
		openCodeWorkload(c, in, &spec)
	}
	spec.Secrets = append(spec.Secrets, harnessSecrets(c, in)...)
	spec.Network = runNetwork(c, in)
	commitIdentity(&spec, in.Bot)
	return spec
}

// commitIdentity makes a GitHub App's bot the author and committer of every
// commit in the Run: git reads GIT_AUTHOR_* and GIT_COMMITTER_* over any
// user.name and user.email, the image's system config included.
func commitIdentity(spec *lux.Spec, bot *forge.BotIdentity) {
	if bot == nil || bot.Name == "" {
		return
	}
	if spec.Env == nil {
		spec.Env = map[string]string{}
	}
	spec.Env["GIT_AUTHOR_NAME"], spec.Env["GIT_AUTHOR_EMAIL"] = bot.Name, bot.Email
	spec.Env["GIT_COMMITTER_NAME"], spec.Env["GIT_COMMITTER_EMAIL"] = bot.Name, bot.Email
}

// repoSecrets are the forge-token secrets a spec declares, and which one
// each repository (by spec name) clones and pushes with.
type repoSecrets struct {
	name map[string]string
	list []lux.Secret
}

// credentialSecrets names each repository's token: gitTokenSecret for
// ForgeToken (every repository, with a PAT), and for a repository whose
// own token differs (a GitHub App installed on another owner)
// gitTokenSecret_<OWNER>, a name a resume can supply again from the owner
// alone (ownerOfSecret).
func credentialSecrets(in specInput) repoSecrets {
	out := repoSecrets{name: map[string]string{}}
	add := func(name, value string) {
		if !slices.ContainsFunc(out.list, func(s lux.Secret) bool { return s.Name == name }) {
			out.list = append(out.list, lux.Secret{Name: name, Value: value})
		}
	}
	for _, r := range in.Repos {
		name := lux.SpecName(r.Name)
		token, secret := in.ForgeToken, gitTokenSecret
		if own := in.RepoTokens[name]; own != "" && own != in.ForgeToken {
			owner, _, _ := strings.Cut(forge.SlugFromURL(r.URL), "/")
			token, secret = own, ownerSecret(owner)
		}
		if token == "" {
			continue
		}
		out.name[name] = secret
		add(secret, token)
	}
	return out
}

// ownerSecret is the token secret for a repository owner's installation.
// GitHub logins are letters, digits and hyphens: the hyphen becomes an
// underscore, which ownerOfSecret reverses.
func ownerSecret(owner string) string {
	return gitTokenSecret + "_" + strings.ToUpper(strings.ReplaceAll(owner, "-", "_"))
}

// ownerOfSecret is the owner an ownerSecret names, or "".
func ownerOfSecret(name string) string {
	owner, ok := strings.CutPrefix(name, gitTokenSecret+"_")
	if !ok {
		return ""
	}
	return strings.ToLower(strings.ReplaceAll(owner, "_", "-"))
}

// runNetwork is a Run's network: unrestricted when it may reach any host,
// else its lists with what its harness needs (egress). The scripted agent
// (toolsOnly) runs no harness.
func runNetwork(c AgentConfig, in specInput) *lux.Network {
	if in.Anywhere {
		return &lux.Network{Unrestricted: true}
	}
	var harness []string
	if !c.toolsOnly {
		harness = harnessHosts(in.Harness, in.native(capabilities.NativeWebSearch))
	}
	return egress(c, in.Egress, harness)
}

// harnessHosts are the hosts a harness reaches from the container on its
// own: OpenCode's websearch tool calls Exa's MCP server
// (https://mcp.exa.ai/mcp), listed only for a Run granted web search.
// Claude Code's and Codex's search go through the LLM proxy.
func harnessHosts(harness string, webSearch bool) []string {
	if !webSearch || harness == delivery.HarnessClaudeCode || harness == delivery.HarnessCodex {
		return nil
	}
	return []string{"mcp.exa.ai"}
}

// runWeb is what a Run on a real harness reaches of the web, as its spec
// configures it: search as each harness turns it on (Codex's pin, which a
// tier may replace on a restricted Run), and fetch on a harness that has a
// fetch tool, reaching any host on an unrestricted network or else the
// hosts on its list that are not the model's, dude's tools or the harness's
// own.
func runWeb(c AgentConfig, in specInput) delivery.Web {
	search := in.native(capabilities.NativeWebSearch)
	web := delivery.Web{Search: search, Fetch: in.native(capabilities.NativeWebFetch) && in.Harness != delivery.HarnessCodex}
	if search && in.Harness == delivery.HarnessCodex {
		settings, _ := codexSettings(c, in)
		web.Search = slices.Contains(settings, "web_search="+tomlString("live")) ||
			slices.Contains(settings, "web_search="+tomlString("cached"))
	}
	network := runNetwork(c, in)
	if network.Unrestricted {
		web.AnyHost = true
		return web
	}
	var skip []lux.EgressRule
	for _, h := range harnessHosts(in.Harness, search) {
		r, _ := lux.ParseEgressRule(h)
		skip = append(skip, r)
	}
	for _, raw := range []string{c.LLMURL, c.ToolsURL} {
		if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
			r, _ := lux.ParseEgressRule(strings.ToLower(u.Hostname()))
			skip = append(skip, r)
		}
	}
	for _, e := range network.Egress {
		if !slices.Contains(skip, e) {
			web.Hosts = append(web.Hosts, e.Host+e.CIDR)
		}
	}
	return web
}

// openCodeWorkload: the image's OpenCode config defines the two providers,
// reading the URL and key from DUDE_LLM_URL and DUDE_LLM_KEY; the Run adds
// its model, declared under the provider its name goes through with its
// tier's options and headers, all of which OpenCode deep-merges over that
// file (OPENCODE_CONFIG_CONTENT). With every model declared there, OpenCode's
// fetch of models.opencode.ai at start is never needed, and egress refuses
// it: OPENCODE_DISABLE_MODELS_FETCH turns it off.
func openCodeWorkload(c AgentConfig, in specInput, spec *lux.Spec) {
	if c.LLMURL != "" {
		spec.Env["DUDE_LLM_URL"] = c.LLMURL
	}
	var denied []string
	if !in.native(capabilities.NativeWebFetch) {
		denied = append(denied, "webfetch")
	}
	config := openCodeConfigDenying(in.Model, in.Effort, in.Options, in.Headers, denied)
	spec.Env["OPENCODE_CONFIG_CONTENT"] = withOpenCodeWebSearch(config, in.native(capabilities.NativeWebSearch))
	spec.Env["OPENCODE_DISABLE_MODELS_FETCH"] = "1"
	// OpenCode 1.x's websearch tool exists only with Exa on; its host is
	// on the list of every OpenCode Run granted web search (harnessHosts).
	// 2.x ignores the variable: its config says (withOpenCodeWebSearch).
	if in.native(capabilities.NativeWebSearch) {
		spec.Env["OPENCODE_ENABLE_EXA"] = "1"
	}
}

// withOpenCodeWebSearch adds OpenCode 2's web search selection to a Run's
// config: granted, the keyless Exa provider ({"provider":"exa"}, mcp.exa.ai,
// the host harnessHosts allows); otherwise off (false). 2.x always has its
// websearch tool, and with no provider chosen it asks the client to pick
// one in a form lux cannot answer, so the search is cancelled; false
// removes the tool. OpenCode 2.6.4 packages/schema/src/config/websearch.ts.
// OpenCode 1.x does not know the key and ignores it (1.18.32, run with
// both values).
func withOpenCodeWebSearch(config string, granted bool) string {
	var m map[string]any
	if json.Unmarshal([]byte(config), &m) != nil {
		return config
	}
	m["websearch"] = false
	if granted {
		m["websearch"] = map[string]any{"provider": "exa"}
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// harnessSecrets supplies the harness-specific LLM key and Codex config.toml.
// Submit and resume both need these values; lux does not retain them.
func harnessSecrets(c AgentConfig, in specInput) []lux.Secret {
	if fakeagent.Is(in.Model) {
		return nil
	}
	var out []lux.Secret
	key := "DUDE_LLM_KEY"
	switch in.Harness {
	case delivery.HarnessClaudeCode:
		key = "ANTHROPIC_API_KEY"
	case delivery.HarnessCodex:
		key = "OPENAI_API_KEY"
		settings, _ := codexSettings(c, in)
		out = append(out, lux.Secret{Name: "CODEX_CONFIG", Value: strings.Join(settings, "\n") + "\n",
			As: "file", Path: agentHome + "/.codex/config.toml"})
	}
	if c.LLMKey != "" {
		out = append(out, lux.Secret{Name: key, Value: c.LLMKey, As: "env"})
	}
	return out
}

// claudeCodeWorkload runs Claude Code on the tier's model, against the
// proxy's Anthropic Messages API. Its session lives in $HOME/.claude, under
// the home state volume every Run has.
//
// Thinking is asked for summarized (--thinking-display, a flag Claude Code
// does not list): without it, thinking comes back with empty text, and no
// setting or variable does the same. Effort none turns thinking off; an
// unset effort leaves the model's own.
//
// Before each WebFetch, Claude Code asks api.anthropic.com
// (/api/web/domain_info) whether the page's host is blocklisted: egress
// refuses that host, so every fetch failed, and allowing it would tell
// Anthropic every host an agent reads. skipWebFetchPreflight turns the
// check off; --settings takes it as inline JSON. Claude Code keeps only the
// last --settings it is given, so a tier's own is merged into dude's
// (claudeCodeArgs) rather than following it.
//
// WebSearch and WebFetch are Claude Code's own tools; one the Run's
// capabilities do not grant is named in --disallowedTools, which removes
// it from the model's tools in every permission mode. The flag takes a
// variadic list, so it goes before --settings, which ends it.
func claudeCodeWorkload(c AgentConfig, in specInput, spec *lux.Spec) {
	spec.Labels["dude.harness"] = delivery.HarnessClaudeCode
	spec.Workload.Adapter = delivery.HarnessClaudeCode
	settings, args, _ := claudeCodeArgs(in.Options)
	cmd := []string{"claude", "--model", in.Model, "--permission-mode", "bypassPermissions", "--thinking-display", "summarized"}
	if denied := claudeCodeDisallowed(in); len(denied) > 0 {
		cmd = append(append(cmd, "--disallowedTools"), denied...)
	}
	cmd = append(cmd, "--settings", settings)
	switch in.Effort {
	case "":
	case "none":
		cmd = append(cmd, "--thinking", "disabled")
	default:
		cmd = append(cmd, "--effort", in.Effort)
	}
	spec.Workload.Command = append(cmd, args...)
	if c.LLMURL != "" {
		spec.Env["ANTHROPIC_BASE_URL"] = anthropicBaseURL(c.LLMURL)
	}
	// Shell commands stay in the foreground, where the turn waits for them
	// and lux sees them; nothing updates the binary or calls home.
	spec.Env["CLAUDE_CODE_DISABLE_BACKGROUND_TASKS"] = "1"
	spec.Env["DISABLE_AUTOUPDATER"] = "1"
	spec.Env["CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"] = "1"
	if len(in.Headers) > 0 {
		var lines []string
		for _, name := range slices.Sorted(maps.Keys(in.Headers)) {
			lines = append(lines, name+": "+in.Headers[name])
		}
		spec.Env["ANTHROPIC_CUSTOM_HEADERS"] = strings.Join(lines, "\n")
	}
}

// claudeCodeArgs are a Claude Code Run's --settings value and the tier's
// other args. Each of the tier's `--settings <json>` (or --settings=) that
// is a JSON object is merged into dude's, later keys over earlier, with
// skipWebFetchPreflight true whatever it says; one that is not (a file
// path, which dude cannot read to merge) is dropped and named.
func claudeCodeArgs(options map[string]any) (settings string, args, dropped []string) {
	merged := map[string]any{}
	for list, i := harnessArgs(options), 0; i < len(list); i++ {
		arg, value := list[i], ""
		switch {
		case arg == "--settings" && i+1 >= len(list):
			dropped = append(dropped, arg)
			continue
		case arg == "--settings":
			i++
			value = list[i]
		case strings.HasPrefix(arg, "--settings="):
			value = strings.TrimPrefix(arg, "--settings=")
		default:
			args = append(args, arg)
			continue
		}
		var tier map[string]any
		if err := json.Unmarshal([]byte(value), &tier); err != nil || tier == nil {
			dropped = append(dropped, "--settings "+value)
			continue
		}
		maps.Copy(merged, tier)
	}
	merged["skipWebFetchPreflight"] = true
	b, _ := json.Marshal(merged)
	return string(b), args, dropped
}

// anthropicBaseURL is the proxy's URL as Claude Code takes it: without the
// /v1 it adds to every path itself.
func anthropicBaseURL(llmURL string) string {
	return strings.TrimSuffix(strings.TrimRight(llmURL, "/"), "/v1")
}

// claudeCodeDisallowed are Claude Code's native tools the Run is not granted.
func claudeCodeDisallowed(in specInput) []string {
	var out []string
	if !in.native(capabilities.NativeWebSearch) {
		out = append(out, "WebSearch")
	}
	if !in.native(capabilities.NativeWebFetch) {
		out = append(out, "WebFetch")
	}
	return out
}

// codexWorkload runs Codex on the tier's model through a provider of its
// own, "dude": the proxy's Responses API (the only one the proxy passes
// reasoning summaries on), keyed by OPENAI_API_KEY, which lux also writes
// as Codex's auth.json. Its session lives in $HOME/.codex, under the home
// state volume.
//
// Codex sends reasoning only for a model it knows does summaries, and it
// does not know the proxy's names: model_supports_reasoning_summaries says
// so. Effort none or unset sends no effort.
//
// The same settings are also Codex's config.toml, a file secret in
// $HOME/.codex: lux's adapter adds its MCP servers as -c overrides after
// app-server, and Codex 0.144 then drops every -c given before the
// subcommand, these included. The file is read either way. A tier's args
// go the same way (codexSettings): only its -c overrides, as lines of the
// file, since any other argument before app-server is dropped too.
//
// Codex's web search is the Responses API's hosted web_search tool: OpenAI
// runs the search, through the proxy, so egress never sees it. Codex 0.144
// sends it by default ("cached", which full access promotes to live); dude
// pins "live" on every Run granted web search so a later default cannot
// turn it off, and "disabled" on one that is not. A tier's -c web_search
// replaces the pin, except on a Run that may reach any host or is not
// granted web search. Codex has no fetch tool of its own: web_fetch has
// nothing to turn off there.
func codexWorkload(c AgentConfig, in specInput, spec *lux.Spec) {
	spec.Labels["dude.harness"] = delivery.HarnessCodex
	spec.Workload.Adapter = delivery.HarnessCodex
	settings, _ := codexSettings(c, in)
	cmd := []string{"codex"}
	for _, s := range settings {
		cmd = append(cmd, "-c", s)
	}
	spec.Workload.Command = cmd
}

// codexSettings are a Codex Run's config.toml lines (key=value), and the
// tier's args it drops. Each `-c key=value` (or --config) in the args
// replaces dude's line for that key or adds one; the value is a JSON
// string, number, boolean or array of those, or else a bare word, taken as
// a string, as Codex takes an unparseable value. An override inside or
// above a table dude sets (model_providers.dude.*) would rewrite it, and is
// dropped, as is web_search on a Run that may reach any host (live there
// whatever the tier says) or is not granted web search (disabled there),
// and every other argument.
func codexSettings(c AgentConfig, in specInput) (settings, dropped []string) {
	provider := "{name=" + tomlString("dude") + ", base_url=" + tomlString(c.LLMURL) +
		", env_key=" + tomlString("OPENAI_API_KEY") + ", wire_api=" + tomlString("responses")
	if len(in.Headers) > 0 {
		var kv []string
		for _, name := range slices.Sorted(maps.Keys(in.Headers)) {
			kv = append(kv, tomlString(name)+"="+tomlString(in.Headers[name]))
		}
		provider += ", http_headers={" + strings.Join(kv, ", ") + "}"
	}
	provider += "}"
	settings = []string{
		"approval_policy=" + tomlString("never"),
		"sandbox_mode=" + tomlString("danger-full-access"),
		"check_for_update_on_startup=false",
		"model=" + tomlString(in.Model),
		"model_provider=" + tomlString("dude"),
		"model_providers.dude=" + provider,
		"model_reasoning_summary=" + tomlString("auto"),
		"model_supports_reasoning_summaries=true",
	}
	if in.Effort != "" && in.Effort != "none" {
		settings = append(settings, "model_reasoning_effort="+tomlString(in.Effort))
	}
	search := in.native(capabilities.NativeWebSearch)
	webSearch := "disabled"
	if search {
		webSearch = "live"
	}
	settings = append(settings, "web_search="+tomlString(webSearch))
	args := harnessArgs(in.Options)
	for i := 0; i < len(args); i++ {
		arg, override := args[i], ""
		switch {
		case (arg == "-c" || arg == "--config") && i+1 < len(args):
			i++
			override = args[i]
		case strings.HasPrefix(arg, "--config="):
			override = strings.TrimPrefix(arg, "--config=")
		default:
			dropped = append(dropped, arg)
			continue
		}
		key, raw, _ := strings.Cut(override, "=")
		key = strings.TrimSpace(key)
		value, ok := codexValue(strings.TrimSpace(raw))
		at := slices.IndexFunc(settings, func(s string) bool { k, _, _ := strings.Cut(s, "="); return k == key })
		nested := slices.ContainsFunc(settings, func(s string) bool {
			k, _, _ := strings.Cut(s, "=")
			return key == "model_providers.dude" || strings.HasPrefix(key, k+".") || strings.HasPrefix(k, key+".")
		})
		if !ok || !codexKey.MatchString(key) || nested || ((in.Anywhere || !search) && key == "web_search") {
			dropped = append(dropped, arg+" "+override)
			continue
		}
		if at >= 0 {
			settings[at] = key + "=" + value
		} else {
			settings = append(settings, key+"="+value)
		}
	}
	return settings, dropped
}

// codexKey is a dotted TOML key of bare parts, as -c takes one.
var codexKey = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*$`)

// codexValue is an override's value as TOML, and whether dude can write it.
func codexValue(raw string) (string, bool) {
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		// Not JSON: a bare word is a string; TOML's own syntax is not read.
		if raw == "" || strings.ContainsAny(raw[:1], `"'[{`) {
			return "", false
		}
		return tomlString(raw), true
	}
	scalar := func(v any) (string, bool) {
		switch x := v.(type) {
		case string:
			return tomlString(x), true
		case bool, float64:
			b, _ := json.Marshal(x)
			return string(b), true
		}
		return "", false
	}
	list, isList := v.([]any)
	if !isList {
		return scalar(v)
	}
	items := make([]string, 0, len(list))
	for _, item := range list {
		s, ok := scalar(item)
		if !ok {
			return "", false
		}
		items = append(items, s)
	}
	return "[" + strings.Join(items, ", ") + "]", true
}

// tomlString is s as a TOML basic string: a JSON string is one, once DEL,
// which JSON leaves raw and TOML does not allow raw, is escaped too.
func tomlString(s string) string {
	b, _ := json.Marshal(s)
	return strings.ReplaceAll(string(b), "\x7f", `\u007f`)
}

// harnessArgs are a tier's extra command-line arguments for Claude Code or
// Codex: its options' "args", a list of strings. Claude Code's are appended
// to its command; Codex takes only their -c overrides (codexSettings).
// Anything else in options is OpenCode's and means nothing to them
// (ignoredOptions names it).
func harnessArgs(options map[string]any) []string {
	list, _ := options["args"].([]any)
	var out []string
	for _, a := range list {
		if s, ok := a.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// ignoredOptions are the keys of a tier's options a Run on harness does
// not use: every key but "args" on Claude Code or Codex, none on OpenCode.
func ignoredOptions(harness string, options map[string]any) []string {
	if harness != delivery.HarnessClaudeCode && harness != delivery.HarnessCodex {
		return nil
	}
	var out []string
	for _, k := range slices.Sorted(maps.Keys(options)) {
		if k != "args" {
			out = append(out, k)
		}
	}
	return out
}

// submittedHarness is the harness a resumed Run goes on with: the one it
// was submitted on (runs.harness), whatever its role says now, since lux
// resumes the command the spec named. A scripted Run, or one from before
// the column was kept, takes the role's.
func submittedHarness(ranOn, role string) string {
	switch ranOn {
	case delivery.HarnessOpenCode, delivery.HarnessClaudeCode, delivery.HarnessCodex:
		return ranOn
	}
	return role
}

// logIgnoredOptions says which of the tier's options a Run on Claude Code
// or Codex leaves out (only "args" means anything to them), which of
// its args Codex leaves out (all but its -c overrides), and which tier
// --settings Claude Code leaves out (all but inline JSON).
func (s *Syncer) logIgnoredOptions(r phaseRun, in specInput) {
	if s.Log == nil {
		return
	}
	if ignored := ignoredOptions(in.Harness, in.Options); len(ignored) > 0 {
		s.Log.Info("the tier's options other than args are OpenCode's; ignored on this harness",
			"run", r.ID, "harness", in.Harness, "tier", in.ModelTier, "ignored", ignored)
	}
	if in.Harness == delivery.HarnessCodex {
		if _, dropped := codexSettings(s.Agent, in); len(dropped) > 0 {
			s.Log.Warn("Codex takes only -c key=value args from a tier, written to its config.toml; dropped the rest",
				"run", r.ID, "tier", in.ModelTier, "dropped", dropped)
		}
	}
	if in.Harness == delivery.HarnessClaudeCode {
		if _, _, dropped := claudeCodeArgs(in.Options); len(dropped) > 0 {
			s.Log.Warn("Claude Code takes a tier's --settings only as inline JSON, merged into dude's; dropped the rest",
				"run", r.ID, "tier", in.ModelTier, "dropped", dropped)
		}
	}
}

// OpenCode v1.18.21's ACP bridge drops subagent permission asks, hanging the
// parent's task call. Runs are unattended; the user "*" rule overrides
// OpenCode's built-in asks so neither parent nor subagent waits for approval.
// OpenCode 2 migrates the 1.x permission map into its own rules; a child's
// ask that still comes is a session/request_permission of the Run's
// session, which lux answers allow-once (translate_opencode2.go).
var openCodePermissions = map[string]any{"*": "allow"}

// openCodeConfig is a Run's model and its tier's settings as OpenCode
// config.
//
// OpenCode refuses a model its provider does not declare (Model not found),
// so the model is declared here under the provider its name goes through
// (llm.Provider): any name the proxy serves works with no change to the
// image. OpenCode deep-merges this over the image's file, so a model the
// image already declares keeps its limit and reasoning flag; one it does
// not gets OpenCode's defaults (no context limit, so no automatic
// compaction; 32000 output tokens).
//
// The tier's effort and options go in the model's options, which OpenCode
// sends on every request (an agent's variant does not take effect, and the
// AI SDK drops keys it does not know without a word); its headers in the
// model's headers, likewise sent on every request.
func openCodeConfig(model, effort string, options map[string]any, headers map[string]string) string {
	return openCodeConfigDenying(model, effort, options, headers, nil)
}

// openCodeConfigDenying is openCodeConfig with OpenCode's permission
// "deny" on each of denied (its tool names, "webfetch"): the "*" allow
// sorts first in the JSON, and OpenCode's last matching rule wins.
func openCodeConfigDenying(model, effort string, options map[string]any, headers map[string]string, denied []string) string {
	provider := llm.Provider(model)
	entry := map[string]any{"options": llm.ModelOptions(model, effort, options)}
	if len(headers) > 0 {
		entry["headers"] = headers
	}
	permission := openCodePermissions
	if len(denied) > 0 {
		permission = maps.Clone(openCodePermissions)
		for _, name := range denied {
			permission[name] = "deny"
		}
	}
	config := map[string]any{
		"model":      provider + "/" + model,
		"permission": permission,
		"provider":   map[string]any{provider: map[string]any{"models": map[string]any{model: entry}}},
	}
	b, _ := json.Marshal(config)
	return string(b)
}

// colourEnv makes the tools an agent runs colour their output, though it
// goes to a pipe rather than a terminal: pytest's failures in red, ls. The
// chat renders the colour; the agent reads past it. git is left plain: a
// color.ui setting reaches every git a test or script runs as well, and
// code that reads git's output (a diff parser) then sees escape codes, so
// a repository's own tests failed in every Run and nowhere else.
var colourEnv = map[string]string{
	"TERM":           "xterm-256color",
	"FORCE_COLOR":    "1", // node, many Python tools
	"CLICOLOR_FORCE": "1", // BSD-style tools, ls on some systems
	"PY_COLORS":      "1", // pytest
}

// DudeGitConfig is the image's git config file (images/runtime/git-config)
// setting core.hooksPath to /usr/local/share/dude/git-hooks, where the
// image keeps dude's commit hook under each hook's name.
const DudeGitConfig = "/usr/local/share/dude/git-config"

// GitConfig adds key=value to env as a git setting of command scope
// (GIT_CONFIG_COUNT, GIT_CONFIG_KEY_<n>, GIT_CONFIG_VALUE_<n>), after any
// env holds already, so no setting replaces another's index.
func GitConfig(env map[string]string, key, value string) {
	n, _ := strconv.Atoi(env["GIT_CONFIG_COUNT"])
	env[fmt.Sprintf("GIT_CONFIG_KEY_%d", n)] = key
	env[fmt.Sprintf("GIT_CONFIG_VALUE_%d", n)] = value
	env["GIT_CONFIG_COUNT"] = strconv.Itoa(n + 1)
}

// workloadGitConfig is every Run's git configuration, through its
// environment rather than a file in the image. include.path names
// DudeGitConfig in command scope, so its core.hooksPath outranks any a
// repository (husky, lefthook), worktree or the agent's global config
// sets: dude's hook adds the co-authors, then runs the hook that setting
// names. git skips an include whose file is missing, so an image without
// dude's layer runs the repository's hooks as git would, without
// co-authors.
func workloadGitConfig(env map[string]string) {
	GitConfig(env, "include.path", DudeGitConfig)
}

// egress is a Run's network: the operator's floor (agent.egress), the
// Run's own list (RunEgress), the LLM API's host, the hosts its harness
// needs (harnessHosts) and dude's tools, each rule once, in that order.
// "*" in either list turns filtering off. With nothing listed anywhere and
// no model's host, filtering is off rather than leaving an agent that
// cannot reach its own model; the harness's hosts and the tools alone
// restrict nothing. Every entry is one lux takes (LoadAgentConfig refuses
// others in the operator's list, the API in the Run's own); were one not,
// lux would refuse the Run rather than run it with less listed.
func egress(c AgentConfig, own, harness []string) *lux.Network {
	n := &lux.Network{}
	seen := map[lux.EgressRule]bool{}
	add := func(entry string) {
		if r, _ := lux.ParseEgressRule(strings.ToLower(entry)); !seen[r] {
			seen[r] = true
			n.Egress = append(n.Egress, r)
		}
	}
	for _, e := range slices.Concat(c.Egress, own) {
		if e = strings.TrimSpace(e); e == "*" {
			return &lux.Network{Unrestricted: true}
		} else if e != "" {
			add(e)
		}
	}
	if u, err := url.Parse(c.LLMURL); err == nil && u.Hostname() != "" {
		add(u.Hostname())
	}
	if len(n.Egress) == 0 && !c.toolsOnly {
		return &lux.Network{Unrestricted: true}
	}
	for _, h := range harness {
		add(h)
	}
	if u, err := url.Parse(c.ToolsURL); err == nil && u.Hostname() != "" {
		add(u.Hostname())
	}
	return n
}

// RunEgress is the list a Run of a project gets on top of the operator's:
// its organisation's and its project's (mode "add"), or its project's
// alone (mode "only"), each entry once.
func RunEgress(org, project []string, mode string) []string {
	if mode == "only" {
		org = nil
	}
	var out []string
	for _, e := range slices.Concat(org, project) {
		if !slices.Contains(out, e) {
			out = append(out, e)
		}
	}
	return out
}
