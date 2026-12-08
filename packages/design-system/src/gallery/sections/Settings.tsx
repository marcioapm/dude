import { useState } from "react";
import { Block, Col, Label, Panes, Section, type PaneMode } from "../Frame.tsx";
import { MarkdownDocument } from "../../components/MarkdownDocument.tsx";
import { PromptHistory, type PromptHistoryVersion } from "../../components/PromptHistory.tsx";
import { AgentAvatar } from "../../components/AgentAvatar.tsx";
import { EpicCard, EpicRow, type EpicSummary } from "../../components/EpicCard.tsx";
import { PeerWaitMark } from "../../components/Peer.tsx";
import { Segmented } from "../../components/ScreenHeader.tsx";
import { SettingRow, SettingSource, SettingsHeader, SettingsLayout, SettingsMeta, SettingsNote, SettingsSection, Switch } from "../../components/Settings.tsx";
import { Input } from "../../primitives/Input.tsx";
import { Badge } from "../../primitives/Badge.tsx";
import { Button } from "../../primitives/Button.tsx";
import { FormActions, KeyValueList, Callout } from "../../primitives/Layout.tsx";
import { SearchResultList, SearchResultRow } from "../../components/SearchResultRow.tsx";
import { EntityLine } from "../../components/EntityLine.tsx";
import { AuthorLine } from "../../components/PersonAvatar.tsx";
import { RefLead } from "../../components/RefLead.tsx";
import { RemovableList } from "../../components/RemovableList.tsx";
import { SearchPicker } from "../../components/SearchPicker.tsx";
import { GitHubUserLine, type GitHubUser } from "../../components/GitHubUserLine.tsx";
import { PullRequestPanel } from "../../components/PullRequestPanel.tsx";
import { Icon } from "../../icons/index.tsx";
import { Select } from "../../primitives/Select.tsx";
import { Table, TBody, Td, Th, THead, Tr } from "../../primitives/Table.tsx";
import { NumberInput } from "../../primitives/NumberInput.tsx";
import { FitBar, MachineChip, MachineRaises, MachineTip, ProportionBar, ReservedSwatch } from "../../components/Machines.tsx";
import { GivenTo, GivenToFieldset, OverriddenBy, PresetSecrets, SecretName, SecretPicker, SecretsChip, type SecretPick } from "../../components/Secrets.tsx";
import { FlowSteps, NameChips, TierChip, TierLine, TierTip } from "../../components/Tiers.tsx";
import { HostChips } from "../../components/HostChips.tsx";
import { HostPresets, NetworkRefusedNote, RefusedHosts, type HostPreset } from "../../components/Network.tsx";
import { ToolCallCard } from "../../components/ToolCallCard.tsx";
import { egressAllows, egressProblem } from "@dude/domain";
import { SetupScriptDemo } from "./SetupScript.tsx";

const PROMPT = `# Implementer

You take one task, change the repository so it is done, and prove it with tests.

## How to work

1. **Read before you write.** Find where the behaviour lives today.
2. Make the smallest change that fully does the task.
3. Run \`bun test\` before you finish, for {{task.goal}}.

> The reviewers will see your summary and your diff.`;

const VERSIONS: PromptHistoryVersion[] = [
  { id: "v3", number: 3, body: PROMPT, note: "Ask before touching CI", author: { id: "eli", name: "Eli" }, when: "yesterday, 16:42", current: true, sessions: { count: 31, recent: [{ id: "r1", label: "DASH-3 · Implement" }] } },
  { id: "v2", number: 2, body: PROMPT.replace("3. Run", "3. Always run"), note: "Summary format", author: { id: "ana", name: "Ana" }, when: "Sep 24, 11:05", current: false, sessions: { count: 22, recent: [] } },
  { id: "v1", number: 1, body: "Implement this task.", note: "dude’s built-in prompt", author: null, when: "Sep 12, 10:02", current: false, sessions: { count: 4, recent: [] } },
];

const EPIC: EpicSummary = {
  id: "e1",
  title: "Charts v2",
  description: "Replace the hand-rolled SVG charts with one library.",
  lanes: { done: 2, review: 5, progress: 3, backlog: 1 },
  tasks: 11,
  prs: { merged: 1, open: 4 },
  people: [{ id: "ana", name: "Ana Ribeiro" }, { id: "bo", name: "Bo Lind" }],
  costUsd: 8.4,
  when: "updated just now",
  needsYou: 1,
};

function SettingsDemo() {
  const [page, setPage] = useState("implementer");
  const [effort, setEffort] = useState("medium");
  const [on, setOn] = useState(true);
  return (
    <SettingsLayout
      scope={{ title: "Dashboard", subtitle: "Project settings", leading: <AgentAvatar role="system" size="md" /> }}
      current={page}
      onSelect={setPage}
      items={[
        { id: "general", label: "General", icon: "settings" },
        {
          id: "agents",
          label: "Agents",
          icon: "edit",
          note: "2 changed",
          items: [
            { id: "implementer", label: "Implementer", leading: <AgentAvatar role="implementer" size="sm" />, note: "●" },
            { id: "reviewer", label: "Reviewer", leading: <AgentAvatar role="reviewer" size="sm" /> },
          ],
        },
        { id: "delivery", label: "Delivery", icon: "list" },
      ]}
      footer="Anything not changed here follows Acme’s settings."
    >
      <SettingsNote icon="layers">Values marked “From Acme” follow the organisation; change one to override it here.</SettingsNote>
      <SettingsHeader title="Delivery" description="How a task goes from Deliver to a pull request." />
      <SettingsSection title="Review">
        {/* A setting only a project has: its source is the product's default, Reset once changed. */}
        <SettingRow label="Before the pull request" help="When review, simplify and the test pass, Deliver opens the pull request."
          source={<SettingSource source="default" inherited="Open it" />}>
          <Select aria-label="Before the pull request" value="open" options={[{ value: "open", label: "Open it" }]} />
        </SettingRow>
        <SettingRow label="Before the pull request, changed" help="Deliver stops for your review before the pull request: you open it, send feedback, or finish without one."
          source={<SettingSource source="default" inherited="Open it" onReset={() => {}} />}>
          <Select aria-label="Before the pull request, changed" value="ask" options={[{ value: "ask", label: "Ask me first" }]} />
        </SettingRow>
      </SettingsSection>
      <SettingsSection title="Loop">
        <SettingRow label="Review rounds" help="Before the owner is asked." source={<SettingSource source="organization" from="Acme" />}>
          <Input aria-label="Review rounds" defaultValue="5" style={{ width: 80 }} />
        </SettingRow>
        <SettingRow label="Browser test" source={<SettingSource source="project" from="Acme" inherited="off" onReset={() => setOn(false)} />}>
          <Switch checked={on} onCheckedChange={setOn} label={on ? "On" : "Off"} />
        </SettingRow>
        <SettingRow label="Reasoning effort">
          <Select aria-label="Reasoning effort" value={effort} onValueChange={setEffort}
            options={["low", "medium", "high", "max"].map((v) => ({ value: v, label: v }))} />
        </SettingRow>
        <SettingRow label="Secrets" help="A block control: a table and its actions at the column's width." block>
          <Table density="compact" aria-label="Secrets">
            <THead><Tr><Th>Name</Th><Th>Value</Th></Tr></THead>
            <TBody>
              <Tr><Td mono>SEED_LLM_KEY</Td><Td mono muted>…3f9a</Td></Tr>
              <Tr><Td mono>STRIPE_TEST_KEY</Td><Td mono muted>…x7Qb</Td></Tr>
            </TBody>
          </Table>
          <FormActions><Button leadingIcon="plus">Add secret</Button></FormActions>
        </SettingRow>
      </SettingsSection>
    </SettingsLayout>
  );
}

const SIZES = [
  { value: "default", label: "Default", meta: "Standard · 4 CPUs · 8 GiB · 40 GiB", description: "Follows whichever size is the default" },
  { value: "small", label: "Small", meta: "1.5 CPUs · 3.5 GiB · 20 GiB" },
  { value: "standard", label: "Standard", meta: "4 CPUs · 8 GiB · 40 GiB" },
  { value: "large", label: "Large", meta: "8 CPUs · 16 GiB · 80 GiB" },
  { value: "xl", label: "XL", meta: "16 CPUs · 48 GiB · 200 GiB · big" },
];

function MachinesDemo() {
  const [cpus, setCpus] = useState<number | null>(6.5);
  const [memory, setMemory] = useState<number | null>(22.5);
  const [bad, setBad] = useState<number | null>(2.3);
  const [size, setSize] = useState("large");
  return (
    <Col>
      <Label>NumberInput: on step, and off it</Label>
      <div style={{ display: "grid", gridTemplateColumns: "repeat(3, minmax(0, 1fr))", gap: "var(--ds-space-16)", maxWidth: 560 }}>
        <NumberInput label="CPUs" unit="CPUs" value={cpus} onValueChange={setCpus} step={0.5} min={0.5} hint="In steps of 0.5" />
        <NumberInput label="Memory" unit="GiB" value={memory} onValueChange={setMemory} step={0.5} min={0.5} hint="In steps of 0.5 GiB" />
        <NumberInput label="CPUs" unit="CPUs" value={bad} onValueChange={setBad} step={0.5} min={0.5} error="Whole or half CPUs: 0.5, 1, 1.5…" />
      </div>
      <Label>Select, each option with its spec as meta, and a footer</Label>
      <div style={{ maxWidth: 260 }}>
        <Select aria-label="Machine" value={size} onValueChange={setSize} options={SIZES}
          footer={<>CPUs · memory · disk. <a href="#s-machines">Manage sizes in Machines</a></>} />
      </div>
      <Label>FitBar</Label>
      <FitBar share={0.11}>11% of a host</FitBar>
      <FitBar share={0.75}>75% of a host</FitBar>
      <FitBar share={null}>Unknown</FitBar>
      <Label>ProportionBar: one host&apos;s memory</Label>
      <ProportionBar aria-label="A 32 GiB host: 2 GiB kept by Linux and the host, two runs asking 16 each get 15"
        segments={[
          { id: "host", value: 2, kind: "reserved" },
          { id: "a", value: 15, label: "Run A · asks 16 · gets 15" },
          { id: "b", value: 15, label: "Run B · asks 16 · gets 15" },
        ]}
        legend={<><ReservedSwatch />Linux and the host · 2 GiB</>} total="c7a.4xlarge · 32 GiB" />
      <Label>Raised in a task</Label>
      <MachineChip name="Large" spec="4 CPUs · 16 GiB · 40 GiB" raised="for this task"
        tooltip={<MachineTip name="Large">Asked for by run_7f3k (the implementer), 1h ago: jest OOM-killed with --maxWorkers 4 on 8 GiB. Settings name Standard; Reset is on the task's Overview.</MachineTip>} />
      <MachineRaises where="raised in this task" raises={[
        { role: "implementer", label: "Implementer", size: { name: "Large", cpus: 4, memoryMiB: 16384 }, settings: { name: "Standard" },
          detail: "Asked for by run_7f3k, 1h ago: jest OOM-killed with --maxWorkers 4 on 8 GiB", onReset: () => setSize("standard") },
        { role: "implementer", label: "Fixer", size: { name: "Large", cpus: 4, memoryMiB: 16384 }, settings: { name: "Standard" }, detail: null, follows: "implementer" },
      ]} />
      <Label>MachineChip, with its tooltip</Label>
      <MachineChip name="XL" spec="16 CPUs · 48 GiB · 200 GiB"
        tooltip={<MachineTip name="XL">From Checkout’s settings for the Implementer. Set when the session started or last resumed. It asked for 48 GiB and got 45.6.</MachineTip>} />
    </Col>
  );
}

const SECRET_RECIPIENTS = [
  { id: "previews", label: "Previews", description: "Servers and setup scripts of branch previews" },
  { id: "tester", label: "Tester", description: "Runs tests, including against real services" },
  { id: "implementer", label: "Implementer", description: "Implements the task" },
  { id: "fixer", label: "Fixer", description: "Fixes findings and PR feedback" },
  { id: "simplifier", label: "Simplifier", description: "Simplifies the changes" },
  { id: "reviewer", label: "Reviewer", description: "Reviews the changes" },
];

function SecretsDemo() {
  const [given, setGiven] = useState<string[]>(["previews", "tester"]);
  return (
    <Col>
      <Label>A Secrets table: name, Given to, value&apos;s hint</Label>
      <Table density="compact" aria-label="Secrets">
        <THead><Tr><Th width="40%">Name</Th><Th>Given to</Th><Th hideWhenNarrow>Value</Th></Tr></THead>
        <TBody>
          <Tr><Td mono>SNOWFLAKE_PASSWORD</Td><Td><GivenTo given={["Previews", "Tester"]} /></Td><Td mono muted hideWhenNarrow>…7Q2a</Td></Tr>
          <Tr><Td mono>STRIPE_TEST_KEY</Td><Td><GivenTo given={["Previews"]} /></Td><Td mono muted hideWhenNarrow>…91aF</Td></Tr>
          <Tr><Td mono>ALL_ROLES_KEY</Td><Td><GivenTo given={SECRET_RECIPIENTS.map((r) => r.label)} /></Td><Td mono muted hideWhenNarrow>…k3y9</Td></Tr>
          <Tr><Td mono>SUSPENDED_KEY</Td><Td><GivenTo given={[]} /></Td><Td mono muted hideWhenNarrow>…zz01</Td></Tr>
          <Tr><Td mono>STATUSPAGE_KEY</Td><Td><GivenTo given={[]} none="Only automations that pick it" /></Td><Td mono muted hideWhenNarrow>…kk42</Td></Tr>
        </TBody>
      </Table>
      <Label>GivenToFieldset (untick every box for its error)</Label>
      <GivenToFieldset options={SECRET_RECIPIENTS} value={given} onChange={setGiven}
        hint="Agent sessions and previews that start after you save get it."
        error={given.length === 0 ? "Give it to at least one, or don't add it yet" : undefined} />
      <SettingsNote icon="info">Conductor and brainstorm never get secrets: they read text anyone can write, such as PR comments.</SettingsNote>
      <Label>SecretsChip: three, one, a long name; none shows nothing</Label>
      <span style={{ display: "flex", gap: 8, flexWrap: "wrap" }}>
        <MachineChip name="Large" spec="4 CPUs · 16 GiB" />
        <SecretsChip names={["SNOWFLAKE_ACCOUNT", "SNOWFLAKE_USER", "SNOWFLAKE_PASSWORD"]} />
        <SecretsChip names={["STRIPE_TEST_KEY"]} />
        <SecretsChip names={["A_VERY_LONG_SECRET_NAME_THAT_A_PROJECT_REALLY_DID_CHOOSE_FOR_ITS_KEY"]} />
        <SecretsChip names={[]} />
      </span>
      <Label>What redaction leaves in tool output</Label>
      <code className="ds-mono">SNOWFLAKE_PASSWORD=[REDACTED:SNOWFLAKE_PASSWORD]</code>
    </Col>
  );
}

const ORG_SECRETS = [{ name: "GH_TOKEN", hint: "Q8e2" }, { name: "NPM_TOKEN", hint: "x0Lm" }, { name: "SENTRY_TOKEN", hint: "7c1d" }];
const PLATFORM_SECRETS = [{ name: "GH_TOKEN", hint: "pf91" }, { name: "METRICS_READ_TOKEN", hint: "3a0b" }];

function OverriddenTable() {
  return (
    <Table density="compact" aria-label="Secrets">
      <THead><Tr><Th width="40%">Name</Th><Th>Given to</Th><Th hideWhenNarrow>Value</Th></Tr></THead>
      <TBody>
        <Tr><Td wrap><SecretName name="GH_TOKEN" /></Td><Td><GivenTo given={["Implementer", "Fixer"]} /></Td><Td mono muted hideWhenNarrow>…pf91</Td></Tr>
        <Tr>
          <Td wrap><SecretName name="GH_TOKEN" struck from="Acme" /></Td>
          <Td wrap><OverriddenBy name="GH_TOKEN" /></Td><Td mono muted hideWhenNarrow>…Q8e2</Td>
        </Tr>
        <Tr>
          <Td wrap><SecretName name="NPM_TOKEN" from="Acme" /></Td>
          <Td wrap><GivenTo given={["Tester"]} /></Td><Td mono muted hideWhenNarrow>…x0Lm</Td>
        </Tr>
        <Tr>
          <Td wrap><SecretName name="SENTRY_TOKEN" aside="platform has its own" /></Td>
          <Td wrap><GivenTo given={[]} none="Only automations that pick it" /></Td><Td mono muted hideWhenNarrow>…7c1d</Td>
        </Tr>
      </TBody>
    </Table>
  );
}

function OverriddenDemo() {
  return (
    <Col>
      <Label>A project&apos;s Secrets: its own, then Acme&apos;s; Acme&apos;s GH_TOKEN overridden; an organisation row&apos;s aside</Label>
      <OverriddenTable />
      <Label>A picker row disabled by it</Label>
      <SecretPicker orgName="Acme" org={ORG_SECRETS.slice(0, 1)} project={{ name: "platform", secrets: PLATFORM_SECRETS.slice(0, 1) }}
        value={[{ source: "project", name: "GH_TOKEN" }]} onChange={() => {}} />
      <Label>390px</Label>
      <div style={{ width: 390, maxWidth: "100%" }}>
        <OverriddenTable />
      </div>
    </Col>
  );
}

function PickerDemo() {
  const [orgOnly, setOrgOnly] = useState<SecretPick[]>([{ source: "organization", name: "GH_TOKEN" }]);
  const [both, setBoth] = useState<SecretPick[]>([{ source: "organization", name: "SENTRY_TOKEN" }, { source: "project", name: "GH_TOKEN" }]);
  return (
    <Col>
      <Label>An organisation automation: Acme&apos;s only</Label>
      <SecretPicker orgName="Acme" org={ORG_SECRETS} value={orgOnly} onChange={setOrgOnly} />
      <Label>A project automation: both lists, Acme&apos;s GH_TOKEN overridden by platform&apos;s</Label>
      <SecretPicker orgName="Acme" org={ORG_SECRETS} project={{ name: "platform", secrets: PLATFORM_SECRETS }} value={both} onChange={setBoth} />
      <Label>None yet</Label>
      <SecretPicker orgName="Acme" org={[]} project={{ name: "platform", secrets: [] }} value={[]} onChange={() => {}} />
      <Label>Disabled (a reader)</Label>
      <SecretPicker orgName="Acme" org={ORG_SECRETS} value={orgOnly} onChange={() => {}} disabled />
      <Label>One of dude&apos;s agents: no picker, what its role is ticked for</Label>
      <PresetSecrets role="Tester" given={[{ from: "Acme", names: ["NPM_TOKEN", "SENTRY_TOKEN"] }, { from: "platform", names: ["DATABASE_SEED_URL"] }]} />
      <PresetSecrets role="Investigator" given={[]} none="no secrets: it is not one of the agents a secret is given to" />
      <Label>390px</Label>
      <div style={{ width: 390, maxWidth: "100%" }}>
        <SecretPicker orgName="Acme" org={ORG_SECRETS} project={{ name: "platform", secrets: PLATFORM_SECRETS }} value={both} onChange={setBoth} />
      </div>
    </Col>
  );
}

function TiersDemo() {
  const [model, setModel] = useState("claude-opus-5-5");
  return (
    <Col>
      <Label>TierLine</Label>
      <TierLine icon="brain" tone="info" name="Thinker" description="Reads, plans, judges and tidies. Slow and thorough." />
      <TierLine icon="agent" tone="success" name="Coder" description="Writes and fixes code for hours at a time." />
      <TierLine icon="zap" tone="attention" name="Fast" description="Small, mechanical jobs where speed beats depth." />
      <Label>FlowSteps</Label>
      <FlowSteps steps={[
        { title: "An agent asks for a tier", children: <>Implementer → <code>Coder</code>, set in Agents or a project.</> },
        { title: "dude requests its model", children: <>Coder → <code>claude-opus-5-5</code>, sent as-is on every call.</> },
        { title: "The proxy serves it", children: "That model if it can, or a fallback from its own config. dude doesn’t see which." },
      ]} />
      <Label>NameChips</Label>
      <NameChips label="Names the proxy knows" names={["claude-opus-5-5", "claude-fable-5-1", "gpt-5.6-sol"]} value={model} onPick={setModel} />
      <Label>TierChip, with its tooltip; one with an effort; one with an effort and its tooltip; one with no tier</Label>
      <TierChip tier="Coder" model="claude-opus-5-5"
        tooltip={<TierTip title="Coder" aside="That is what dude asked for; how the proxy served it is the proxy’s to say.">When this session started, Coder asked the proxy for claude-opus-5-5.</TierTip>} />
      <TierChip tier="Coder" model="claude-sonnet-5" effort="medium" />
      <TierChip tier="Thinker" model="claude-opus-5-5" effort="high"
        tooltip={<TierTip title="Thinker" aside="That is what dude asked for; how the proxy served it is the proxy’s to say.">When this session started, Thinker asked the proxy for <code>claude-opus-5-5</code> at effort high; changing Thinker now changes the next session, not this one.</TierTip>} />
      <TierChip model="llm-anthropic/claude-sonnet-5" />
    </Col>
  );
}

const NETWORK_PRESETS: ReadonlyArray<HostPreset> = [
  { name: "GitHub", hosts: ["github.com", "*.github.com", "objects.githubusercontent.com"] },
  { name: "npm", hosts: ["registry.npmjs.org"] },
  { name: "PyPI", hosts: ["pypi.org", "files.pythonhosted.org"] },
];

/** An organisation's switch that lifts the list for one kind of agent, with the risk said beside it while on. */
function BrainstormDemo() {
  const [on, setOn] = useState(true);
  return (
    <SettingsSection>
      <SettingRow label="Brainstorm sessions" help="Let a brainstorm read documentation, competitors’ pages and anything else it finds while it researches. Other agents keep the list.">
        <Switch checked={on} onCheckedChange={setOn}
          label={on ? "On — brainstorm agents may reach any host, to read the web" : "Off — the list above applies to them too"} />
        <SettingsMeta>A change reaches brainstorm agents started after it; one already started, running or parked, keeps the network it had until its session starts a new agent.</SettingsMeta>
        {on ? (
          <Callout tone="danger">
            <b>Anything a page says can steer the agent.</b> A brainstorm has read-only checkouts of the repositories linked to its session, and the model’s key, in its container. A malicious page could talk it into sending them to any host.
          </Callout>
        ) : null}
      </SettingRow>
    </SettingsSection>
  );
}

/** A project's Network page: the organisation's hosts read-only, its own, presets, refused names. */
function NetworkDemo() {
  const org = ["github.com", "*.github.com", "objects.githubusercontent.com"];
  const [own, setOwn] = useState(["pypi.org"]);
  const [refused, setRefused] = useState([
    { name: "files.pythonhosted.org", runs: 12, roles: ["fixer", "implementer"] },
    { name: "registry.npmjs.org", runs: 2, roles: ["reviewer"] },
  ]);
  const [allowed, setAllowed] = useState(false);
  const allow = (names: string[]) => {
    setOwn((o) => [...new Set([...o, ...names])]);
    setRefused((r) => r.filter((x) => !names.includes(x.name)));
  };
  return (
    <Col>
      <Label>An organisation’s page: Brainstorm sessions, on</Label>
      <BrainstormDemo />
      <Label>A project’s page</Label>
      <SettingsSection>
        <SettingRow label="Agents may reach" help="Acme’s hosts, then this project’s. A hostname, an address or a range.">
          <SettingSource source="organization" from="Acme" />
          <HostChips readOnly hosts={org} />
          <Label>jervasion also</Label>
          <HostChips hosts={own} onChange={setOwn} validate={egressProblem} placeholder="a host this project needs" />
          <HostPresets presets={NETWORK_PRESETS} has={(h) => egressAllows([...org, ...own], h)} onAdd={(p) => setOwn((o) => [...new Set([...o, ...p.hosts])])} />
          <Label>Always reachable</Label>
          <HostChips readOnly muted hosts={["llmproxy.example.com", "dude’s tools"]} />
        </SettingRow>
        {refused.length ? (
          <SettingRow label="Refused recently" help="Hosts agents on jervasion tried in the last 7 days and were not allowed to reach." block>
            <RefusedHosts refused={refused} target="jervasion" onAllow={allow} />
          </SettingRow>
        ) : null}
      </SettingsSection>
      <Label>In the Run: a refused call’s note</Label>
      <ToolCallCard name="bash" status="completed" exitCode={1} args={{ command: "uv sync --dev" }}
        output={"error: Failed to fetch: https://files.pythonhosted.org/packages/…/idna-3.19-py3-none-any.whl\n  cause: dns error"}
        note={<NetworkRefusedNote host="files.pythonhosted.org" project="jervasion" organization="Acme" allowed={allowed}
          onAllow={() => setAllowed(true)} onSettings={() => {}} />} />
    </Col>
  );
}

export function SettingsGallerySection({ mode }: { readonly mode: PaneMode }) {
  const [source, setSource] = useState(PROMPT);
  const [prompt, setPrompt] = useState<"add" | "replace" | "inherit">("add");
  return (
    <Section id="settings" title="Settings and projects" intro="Organisation defaults and project overrides, prompts as documents with a history, and a project's epics.">
      <Block id="s-layout" title="Settings page" note="A left menu with sub-pages (the roles under Agents), rows of label and control, and on a project each value's source with Reset.">
        <Panes mode={mode}>
          <SettingsDemo />
        </Panes>
      </Block>
      <Block id="s-repository-setup-script" title="Repository setup script: SetupScriptMark / CodeEditor shell / SizeMeter" note="A repository with a setup script carries a quiet terminal `setup` mark after its name, on the raised shade: a button that opens the script, for readers too, its name saying the repository, the action and its lines. Editors also reach it from the row menu (Setup script…). The script is a CodeEditor in `shell`, its placeholder muted guidance, capped at `maxLines` so the footer stays in sight. The footer's SizeMeter is neutral, attention past 90% of the limit, danger over it. A line that moves git's hooks away is a warning, never a block. The server's refusal is a danger Callout.">
        <Panes mode={mode}>
          <SetupScriptDemo />
        </Panes>
      </Block>
      <Block id="s-network" title="HostChips readOnly / HostPresets / RefusedHosts / NetworkRefusedNote" note="What an agent may reach. An organisation’s hosts on a project’s page are read-only chips under “From Acme”; what is always reachable is muted. Presets add a toolchain by name and tick one the list already reaches whole. Refused recently is a table with Allow on each and Allow all. A switch that lifts the list for one kind of agent (Brainstorm sessions) says, while on, what it risks in a danger Callout under it. In the Run, a tool call whose output names a refused host carries the note as ToolCallCard’s note, under it, never behind a click.">
        <Panes mode={mode}>
          <NetworkDemo />
        </Panes>
      </Block>
      <Block id="s-search" title="SearchResultRow" note="Memory's search: a ranked row per memory, task, epic or project in ArtifactRow's anatomy. The lead says what it is in the sidebar's grammar; which search found it is a quiet fact; why it ranked where it did is behind the click. No score chips, no bars.">
        <Panes mode={mode}>
          <SearchResultList>
            <SearchResultRow rank={1} lead={{ type: "memory" }} title="GitHub retries a delivery for up to 3 days; dedupe on X-GitHub-Delivery"
              facts={["words and meaning", "control-plane"]} defaultExpanded>
              <span>GitHub re-sends a webhook delivery it thinks failed for up to 3 days, with the same X-GitHub-Delivery id.</span>
              <KeyValueList items={[
                { label: "Words", value: "#1 · ts_rank_cd 0.612", mono: true },
                { label: "Meaning", value: "#1 · cosine distance 0.182", mono: true },
                { label: "Score", value: "0.0328 = 1/(60+1) + 1/(60+1)", mono: true },
              ]} />
              <div><Button size="sm" variant="secondary" leadingIcon="edit">Open memory</Button></div>
            </SearchResultRow>
            <SearchResultRow rank={2} lead={{ type: "task", taskKey: "WI-2402", status: "running" }}
              title="Dedupe deliveries by X-GitHub-Delivery across restarts" facts={["words and meaning", "control-plane"]}>
              <span>Goal: a redelivered webhook is processed once.</span>
            </SearchResultRow>
            <SearchResultRow rank={3} lead={{ type: "epic" }} title="Webhook reliability" facts={["words and meaning", "control-plane"]}>
              <span>Every GitHub webhook is verified, deduplicated and retried.</span>
            </SearchResultRow>
            <SearchResultRow rank={4} lead={{ type: "memory" }} title="4xx from a webhook consumer is never retried"
              badge={<Badge size="sm" emphasis="subtle" icon="clock">Text only</Badge>} facts={["words only", "control-plane"]}>
              <span>Only 5xx and timeouts are retried.</span>
            </SearchResultRow>
            <SearchResultRow rank={5} lead={{ type: "project", id: "p", name: "control-plane" }} title="control-plane" facts={["meaning only"]} />
          </SearchResultList>
        </Panes>
      </Block>
      <Block id="s-lines" title="EntityLine / AuthorLine / RefLead / RemovableList / SearchPicker" note="A face, a strong name, a muted line: a member, a memory, whoever wrote it — dude too, at a person's size. RefLead is what a thing is in the sidebar's grammar. RemovableList is what something is about; SearchPicker finds more, a combobox (↑↓, Enter, Escape).">
        <Panes mode={mode}>
          <Col>
            <Label>EntityLine, in a table cell</Label>
            <EntityLine lead={<Icon name="memory" size={16} />} name="Run the control-plane tests against a throwaway database"
              detail="Procedure · learned on WI-2402 · 2h ago" trailing={<Badge size="sm" icon="archive">Archived</Badge>} />
            <Label>EntityLine wrap: a question that reads whole, in a narrow cell</Label>
            <span style={{ display: "block", maxWidth: 240 }}>
              <EntityLine size="sm" wrap name="Should the fixer act on this review comment, or is it a question for the author?"
                detail="ACME-28 · acme#5477" />
            </span>
            <Label>AuthorLine: a person, an agent for a person, dude</Label>
            <AuthorLine author={{ kind: "person", person: { id: "ana", name: "Ana Ribeiro" } }} />
            <AuthorLine author={{ kind: "agent", person: { id: "marcio", name: "Márcio Martins" }, role: "implementer", task: "WI-2402" }} />
            <AuthorLine author={{ kind: "system", reason: "from an answer" }} />
            <Label>RefLead, named</Label>
            <RemovableList onRemove={() => {}} items={[
              { id: "e", label: "Webhook reliability", content: <RefLead type="epic" name="Webhook reliability" named /> },
              { id: "t", label: "WI-2402", content: <RefLead type="task" taskKey="WI-2402" status="running" /> },
              { id: "p", label: "control-plane", content: <RefLead type="project" id="p" name="control-plane" named /> },
            ]} />
            <Label>SearchPicker</Label>
            <SearchPicker<{ id: string; key: string; title: string }>
              label="Find a task" placeholder="A task key or words"
              find={async (q) => [{ id: "1", key: "WI-2401", title: "Add retry with backoff" }, { id: "2", key: "WI-2402", title: "Dedupe deliveries" }]
                .filter((t) => (t.key + t.title).toLowerCase().includes(q.toLowerCase()))}
              optionKey={(t) => t.id}
              renderOption={(t) => <><RefLead type="task" taskKey={t.key} status="queued" /><span>{t.title}</span></>}
              onPick={() => {}} />
          </Col>
        </Panes>
      </Block>
      <Block id="s-reviewers" title="Asking for a review: SearchPicker of GitHubUserLines / PullRequestPanel reviewers" note="Who to ask, as GitHub offers them: its suggestions before any words, people and teams by name after. One already asked is shown, not picked. Picks gather above the field; Backspace drops the last, ⌘Enter asks. In the panel every reviewer keeps a line — a comment, a team, one asked again after a verdict.">
        <Panes mode={mode}>
          <ReviewerDemo />
        </Panes>
      </Block>
      <Block id="s-pr-checks" title="PullRequestPanel: a long list of checks" note="Skipped checks ran nothing: never a row, counted after the line in muted ink, their names in its title. Of the checks that ran, eight show, what needs looking at first — failed, stopped short, running, passed — and the rest open in place behind Show N more (“passing” when that is all they are).">
        <Panes mode={mode}>
          <ChecksDemo />
        </Panes>
      </Block>
      <Block id="s-pr-conflict" title="PullRequestPanel: a conflict with its base" note="The base by name, in mono. For the owner the line ends in Resolve conflicts; while dude resolves it the line says so, attention-toned, and offers nothing; anyone else reads whom it waits on.">
        <Panes mode={mode}>
          <ConflictDemo />
        </Panes>
      </Block>
      <Block id="s-machines" title="NumberInput / Select meta / FitBar / ProportionBar / MachineChip" note="A machine size in the pieces that show it. NumberInput moves in steps (− value + and ↑ ↓), keeps what is typed, and names the step when it is off. A Select option's meta is muted on its line and follows the label into the trigger; description is a line under it; footer sits under the list. FitBar is how much of one host a size takes, words only when nobody knows the host. ProportionBar splits a host's memory, the part nobody gets hatched. MachineChip is the session header's machine, its origin in a tooltip.">
        <Panes mode={mode}>
          <MachinesDemo />
        </Panes>
      </Block>
      <Block id="s-secrets" title="Project secrets: GivenTo / GivenToFieldset / SecretsChip" note="A project secret reaches only who it is given to. GivenTo is a secret's recipients in a table cell, neutral badges, Nobody in muted words. GivenToFieldset is the dialogs' choice of recipients, each with its line; with none ticked it says why in place of its hint. SecretsChip is an agent session's secrets beside its MachineChip: a count, and in its tip the names only, never a value or hint. A session given none, a conductor or a brainstorm, shows no chip.">
        <Panes mode={mode}>
          <SecretsDemo />
        </Panes>
      </Block>
      <Block id="secrets-overridden" title="OverriddenBy / SecretName" note="On a secret a more specific one replaces: the layers glyph and “Overridden by this project’s GH_TOKEN” in muted xs text, in place of Given to or a checkbox’s description; SecretName strikes the row’s own name through in muted ink and marks an inherited row “From Acme”, or ends it with a muted aside. Glyph and words, never colour alone. At 390 too.">
        <Panes mode={mode} stackNarrow>
          <OverriddenDemo />
        </Panes>
      </Block>
      <Block id="secrets-picker" title="SecretPicker / PresetSecrets" note="An automation’s secrets: checkbox groups “Acme’s” and, for a project automation, “platform’s”, side by side and stacked when narrow. Each box is the mono name with its …last4, named “GH_TOKEN (Acme)” so the two GH_TOKENs differ. A name the project also holds cannot be ticked under the organisation: disabled, struck through, described by OverriddenBy. The value records the source as well as the name. One of dude’s agents shows PresetSecrets in its place: what its role is ticked for, read-only.">
        <Panes mode={mode} stackNarrow>
          <PickerDemo />
        </Panes>
      </Block>
      <Block id="s-tiers" title="TierLine / FlowSteps / NameChips / TierChip" note="A model tier in the pieces that show it. TierLine is a tier in a table or picker: its mark, name and what it is for. FlowSteps explains how something works once, in steps side by side. NameChips are suggestions under a field that takes any name. TierChip is the session header's model: the tier and the model it requested, what dude asked for and no more.">
        <Panes mode={mode}>
          <TiersDemo />
        </Panes>
      </Block>
      <Block id="s-markdown" title="MarkdownDocument" note="Reads rendered; Edit swaps in the Markdown source, lightly highlighted, in place; Save or Cancel returns to reading. A prompt (variant prompt, the default) has no measure: it fills the pane, as the role's fields above it do.">
        <Panes mode={mode}>
          <Col>
            <Label>Prompt, with how a project uses it</Label>
            <Segmented label="Prompt" size="sm" value={prompt} onChange={setPrompt}
              options={[{ value: "add", label: "Add to Acme’s" }, { value: "replace", label: "Replace Acme’s" }, { value: "inherit", label: "Use Acme’s" }]} />
            <MarkdownDocument source={source} onSave={setSource} meta="Last changed by Eli · yesterday" />
            <Label>A long line fills the pane (no measure)</Label>
            <MarkdownDocument source={"Review every change against the acceptance criteria first, then the repository's conventions, and say plainly which criterion a finding is about, quoting the line it rests on so the fixer reads the same thing you did."} />
            <Label>Editing, empty</Label>
            <MarkdownDocument source="" onSave={() => {}} defaultEditing emptyText="Nothing added." />
            <Label>Read-only</Label>
            <MarkdownDocument source={"## Notes\n\nNo **Edit** without `onSave`."} />
          </Col>
        </Panes>
      </Block>
      <Block id="s-history" title="PromptHistory" note="Versions newest first; the selected one's changes against the one before, or the whole prompt; the sessions it told; Restore for any but the current.">
        <Panes mode={mode}>
          <PromptHistory versions={VERSIONS} onRestore={() => {}} />
        </Panes>
      </Block>
      <Block id="s-epics" title="EpicCard / EpicRow" note="In progress as cards: progress by lane (each with a word), pull requests, cost and people. Planned and done as quiet rows. A card whose agents wait on each other carries a PeerWaitMark after its title (`waiting`), neutral: it waits on an agent, not on you.">
        <Panes mode={mode}>
          <Col>
            <EpicCard epic={EPIC} />
            <EpicCard epic={{ ...EPIC, id: "e1w", title: "Metric preview" }} waiting={<PeerWaitMark pairs={[["ABS-4", "ABS-2"]]} />}
              actions={<Button size="sm" variant="quiet">State</Button>} />
            <EpicCard epic={{ ...EPIC, id: "e1n", title: "Metric preview, two waits", needsYou: 1 }}
              waiting={<PeerWaitMark pairs={[["ABS-4", "ABS-2"], ["ABS-2", "ABS-1"]]} />} />
            <EpicRow epic={{ ...EPIC, id: "e2", title: "Exports", prs: {}, when: "not started" }} detail="4 tasks" />
            <EpicRow epic={{ ...EPIC, id: "e3", title: "Dark mode", prs: { merged: 3 }, when: "finished Sep 14" }} detail="3 tasks · $2.70" />
          </Col>
        </Panes>
      </Block>
    </Section>
  );
}

interface Reviewer extends GitHubUser {
  readonly reason?: string | undefined;
  readonly asked?: boolean | undefined;
}

const REVIEWERS: ReadonlyArray<Reviewer> = [
  { login: "anaribeiro", name: "Ana Ribeiro", reason: "Changed these files recently" },
  { login: "tokafor", name: "Tom Okafor", reason: "Commented on this pull request" },
  { login: "danabrams", name: "Dana Abrams", reason: "Changed these files recently", asked: true },
  { login: "hanna", name: "Hanna Lindqvist" },
  { login: "ananya-k", name: "Ananya Krishnan" },
  { login: "acme/platform", name: "Platform", team: true, reason: "7 members" },
];

/** GitHub's suggestions before any words; people and teams by name after. */
async function findReviewers(q: string): Promise<ReadonlyArray<Reviewer>> {
  return REVIEWERS.filter((r) => (q ? `${r.login} ${r.name}`.toLowerCase().includes(q.toLowerCase()) : r.reason && !r.team))
    .map((r) => (q && !r.team ? { login: r.login, name: r.name, asked: r.asked } : r));
}

function ReviewerDemo() {
  const [picked, setPicked] = useState<Reviewer[]>([]);
  return (
    <Col>
      <Label>Request review</Label>
      <RemovableList onRemove={(login) => setPicked((l) => l.filter((r) => r.login !== login))}
        items={picked.map((r) => ({ id: r.login, label: r.login, content: <GitHubUserLine user={r} size={20} inline /> }))} />
      <SearchPicker<Reviewer>
        label="Who to ask for a review" placeholder={picked.length ? "Anyone else?" : "Name or GitHub login"} size="sm"
        findOnEmpty clearOnPick find={findReviewers} exclude={new Set(picked.map((r) => r.login))}
        group={(r) => (r.reason && !r.team ? "Suggested by GitHub" : r.team ? "Teams" : "People")}
        renderGroup={(g) => <>{g === "Suggested by GitHub" ? <Icon name="github" size={12} /> : null}{g}</>}
        optionKey={(r) => r.login}
        renderOption={(r) => <GitHubUserLine user={r} detail={r.reason} />}
        optionDisabled={(r) => (r.asked ? "Already asked" : null)}
        empty={(q) => `Nobody who can review this repository matches “${q}”.`}
        onPick={(r) => setPicked((l) => [...l, r])}
        onBackspaceEmpty={() => setPicked((l) => l.slice(0, -1))} />
      <Label>PullRequestPanel, once they review</Label>
      <PullRequestPanel
        pr={{ number: 482, url: "#", title: "Retry webhook deliveries with exponential backoff", repositoryName: "control-plane",
          state: "open", review: "changes_requested", checks: "passing", baseBranch: "main", mergeable: "clean",
          reviews: [
            { login: "danabrams", state: "APPROVED", submittedAt: "2026-10-01T09:00:00Z", rerequested: true },
            { login: "anaribeiro", state: "APPROVED", submittedAt: "2026-10-01T10:00:00Z" },
            { login: "kai-n", state: "CHANGES_REQUESTED", submittedAt: "2026-10-01T10:05:00Z" },
            { login: "tokafor", state: "COMMENTED", submittedAt: "2026-10-01T10:10:00Z" },
            { login: "acme/platform", state: "REQUESTED", team: true },
          ] }}
        factActions={{ reviews: <Button size="sm" variant="quiet">Request review</Button> }} />
    </Col>
  );
}

/** A monorepo's CI: most jobs skipped by path filters, two failing, one cancelled, two still running. */
const MANY_CHECKS = [
  ...["webhooker", "previewer", "exporter", "notifyman", "scheduler", "engine", "collector", "transformer", "lakeman", "backup"].map((name) => ({ name, status: "completed", conclusion: "skipped" })),
  ...Array.from({ length: 6 }, (_, i) => ({ name: `web / unit tests (shard ${i + 1}/6)`, status: "completed", conclusion: "success", durationMs: 380_000 + i * 21_000 })),
  { name: "web / e2e (chromium)", status: "in_progress", conclusion: null },
  { name: "check-sql", status: "completed", conclusion: "failure", durationMs: 73_000 },
  { name: "web / static checks", status: "completed", conclusion: "success", durationMs: 328_000 },
  { name: "integration", status: "completed", conclusion: "failure", durationMs: 43_000 },
  { name: "build-images", status: "queued", conclusion: null },
  { name: "plan", status: "completed", conclusion: "success", durationMs: 109_000 },
  { name: "Scan", status: "completed", conclusion: "success", durationMs: 56_000 },
  { name: "CodeRabbit", status: "completed", conclusion: "neutral" },
  { name: "deploy-preview", status: "completed", conclusion: "cancelled" },
].map((c) => ({ ...c, url: "#" }));
/** Nothing failed or running, one cancelled: not green. */
const STOPPED_CHECKS = [
  { name: "lint", status: "completed", conclusion: "success", durationMs: 41_000 },
  { name: "deploy-preview", status: "completed", conclusion: "cancelled" },
  { name: "web", status: "completed", conclusion: "skipped" },
];
/** Every job filtered out by path. */
const SKIPPED_CHECKS = ["webhooker", "previewer", "exporter"].map((name) => ({ name, status: "completed", conclusion: "skipped" }));

function ChecksDemo() {
  return (
    <Col>
      <Label>Two failing, one cancelled, two running, the rest behind Show more</Label>
      <PullRequestPanel pr={{ number: 6158, url: "#", title: "Scheduler retries a lost lease once", repositoryName: "control-plane", headBranch: "dude/cp-41/attempt-1",
        state: "open", review: "pending", baseBranch: "main", mergeable: "clean", checks: MANY_CHECKS }} />
      <Label>Finished, one cancelled</Label>
      <PullRequestPanel pr={{ number: 6159, url: "#", title: "Docs for the lease retry", repositoryName: "control-plane", state: "open", review: "pending", checks: STOPPED_CHECKS }} />
      <Label>Every check skipped</Label>
      <PullRequestPanel pr={{ number: 6160, url: "#", title: "README typo", repositoryName: "control-plane", state: "open", review: "pending", checks: SKIPPED_CHECKS }} />
    </Col>
  );
}

const CONFLICTING = {
  number: 517, url: "#", title: "Greet in Portuguese", repositoryName: "control-plane", headBranch: "dude/cp-42/attempt-1",
  state: "open", review: "approved", checks: "passing", baseBranch: "main", mergeable: "conflicting", behindBy: 3,
} as const;

/** A pull request that conflicts with its base: for its owner, while dude resolves it, and for anyone else. */
function ConflictDemo() {
  return (
    <Col>
      <Label>Conflicting, for its owner</Label>
      <PullRequestPanel pr={CONFLICTING} factActions={{ base: <Button size="sm">Resolve conflicts</Button> }} />
      <Label>dude is resolving it</Label>
      <PullRequestPanel pr={CONFLICTING} conflict={{ resolving: true }} />
      <Label>Waiting for its owner</Label>
      <PullRequestPanel pr={CONFLICTING} conflict={{ waitingFor: "Ana Ribeiro" }} />
    </Col>
  );
}
