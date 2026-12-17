import { useEffect, useMemo, useState } from "react";
import { Block, Col, Label, Panes, Section, type PaneMode } from "../Frame.tsx";
import { AgentAvatar } from "../../components/AgentAvatar.tsx";
import { ChangedFiles, SessionFacts, SessionRail, SessionRailBlock, ToolUsage } from "../../components/SessionRail.tsx";
import { TerminalLink } from "../../components/ServerRow.tsx";
import { Segmented } from "../../components/ScreenHeader.tsx";
import { Icon } from "../../icons/index.tsx";
import { Cost } from "../../components/Cost.tsx";
import { LiveDiff, type LiveDiffFile } from "../../components/LiveDiff.tsx";
import { FileGallery, FileViewer, groupTime, type FileGroup, type GalleryFile } from "../../components/FileGallery.tsx";
import { SearchSelector } from "../../components/SearchSelector.tsx";
import { SessionHeader } from "../../components/ChatTranscript.tsx";
import { SessionItemContent } from "../../components/SessionList.tsx";
import { StatusMark } from "../../components/StatusMark.tsx";
import { ArtifactPreview } from "../../components/ArtifactPreview.tsx";

const line = (kind: " " | "+" | "-", old: number | null, n: number | null, text: string) => ({ kind, old, new: n, text });

const FILES: LiveDiffFile[] = [
  {
    path: "src/data/revenue.ts", status: "M", additions: 4, deletions: 2,
    hunks: [{ header: "@@ -1,6 +1,8 @@", lines: [
      line(" ", 1, 1, "import { useDashboardData } from '../dashboard';"),
      line("-", 2, null, "import { cache } from './cache';"),
      line("-", 3, null, "const loaded = new Map();"),
      line("+", null, 2, "/**"),
      line("+", null, 3, " * Kept for billing, which imports it: a thin wrapper over the"),
      line("+", null, 4, " * dashboard's loader, so there is one cache."),
      line("+", null, 5, " */"),
      line(" ", 4, 6, "export async function fetchRevenue(range: Range) {"),
    ] }],
  },
  {
    path: "src/charts/Revenue.tsx", status: "M", additions: 1, deletions: 1,
    hunks: [{ header: "@@ -2,4 +2,4 @@", lines: [
      line(" ", 2, 2, "import { scaleLinear } from '@visx/scale';"),
      line("-", 3, null, "import { drawAxis, drawArea } from '../svg/helpers';"),
      line("+", null, 3, "import { AreaClosed } from '@visx/shape';"),
      line(" ", 4, 4, "import { formatUsd } from '../format';"),
    ] }],
  },
];

const NEXT: LiveDiffFile = {
  path: "src/data/revenue.test.ts", status: "A", additions: 3, deletions: 0,
  hunks: [{ header: "@@ -0,0 +1,3 @@", lines: [
    line("+", null, 1, "import { test, expect } from 'bun:test';"),
    line("+", null, 2, "import { fetchRevenue } from './revenue';"),
    line("+", null, 3, "test('fetchRevenue shares the dashboard cache', async () => {});"),
  ] }],
};

/** A session's Conversation / Changes switch, as the app draws it. */
function SessionSwitch({ value: start = "chat" }: { readonly value?: "chat" | "changes" | "events" }) {
  const [value, setValue] = useState(start);
  return (
    <Segmented label="Show" value={value} onChange={setValue}
      options={[
        { value: "chat", label: <><Icon name="message" size={13} />Conversation</> },
        { value: "changes", label: <><Icon name="git-branch" size={13} />Changes 3<span className="ds-live-dot" /></> },
        { value: "events", label: <><Icon name="list" size={13} />Events 128</> },
      ]} />
  );
}

/** Every few seconds the agent writes a little more. */
function LiveDemo() {
  const [files, setFiles] = useState(FILES);
  useEffect(() => {
    const t = setInterval(() => setFiles((f) => (f.length === FILES.length ? [...f, NEXT] : FILES)), 3000);
    return () => clearInterval(t);
  }, []);
  return (
    <div style={{ height: 420, display: "flex" }}>
      <LiveDiff files={files} base="0fff44b9a1" live onOpenFile={() => {}} leading={<SessionSwitch value="changes" />}
        lastChange={{ face: <AgentAvatar role="implementer" size="xs" live />, tool: "Write", path: "revenue.test.ts", when: "just now" }} />
    </div>
  );
}

const T = Date.now();
const GALLERY: GalleryFile[] = [
  { name: "revenue-chart.png", versions: [3, 2, 1].map((v) => ({ id: `png${v}`, name: "revenue-chart.png", contentType: "image/png", sizeBytes: 84_000, createdAt: T - (4 - v) * 3_600_000, role: "implementer" as const, session: "Implement", version: v })) },
  { name: "session.webm", versions: [{ id: "webm", name: "session.webm", contentType: "video/webm", sizeBytes: 4_800_000, createdAt: T - 2_400_000, role: "reviewer", session: "Review · browser", version: 1, description: "The sign-in flow, end to end" }] },
  { name: "walkthrough.webm", versions: [{ id: "walk", name: "walkthrough.webm", contentType: "video/webm", sizeBytes: 6_100_000, createdAt: T - 1_800_000, role: "qa_browser", session: "Test", version: 1, description: "Saving a draft, with its poster", thumbnailId: "walk-poster" }] },
  { name: "DECISION.md", versions: [2, 1].map((v) => ({ id: `md${v}`, name: "DECISION.md", contentType: "text/markdown", sizeBytes: 3_200, createdAt: T - 6_600_000, role: "implementer" as const, session: "Implement", version: v, description: "Why the chart uses visx" })) },
  { name: "coverage.html", versions: [{ id: "html", name: "coverage.html", contentType: "text/html", sizeBytes: 212_000, createdAt: T - 6_600_000, role: "implementer", session: "Implement", version: 1 }] },
];
// A video's thumbnail, as the app would make it from the thumbnail's bytes.
const POSTER = `data:image/svg+xml,${encodeURIComponent('<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 160 90"><rect width="160" height="90" fill="#f4f5f7"/><rect x="12" y="12" width="136" height="10" fill="#d0d4da"/><rect x="12" y="32" width="90" height="8" fill="#9aa3ae"/><rect x="12" y="62" width="40" height="14" rx="3" fill="#3b6fd8"/></svg>')}`;

// ABS-49's case: two testers on one task, the code changed between them, and a reviewer's notes.
const recording = (run: string, name: string, at: number, ext: "mp4" | "webm"): GalleryFile => ({ name, versions: [{
  id: `${run}-${name}`, name, contentType: `video/${ext}`, sizeBytes: 3_400_000, createdAt: at, role: "qa_browser", session: "Test", version: 1, thumbnailId: "poster",
}] });
const T2 = T - 3_600_000;
const T1 = T2 - 3 * 3_600_000 - 36 * 60_000;
const GROUPS: FileGroup[] = [
  { key: "run_t2", label: "Test", role: "qa_browser", at: T2, head: "d09685b",
    files: ["01-sign-in", "02-draft-saved", "03-draft-restored", "04-publish", "05-publish-error", "06-retry", "07-signed-out"].map((n) => recording("t2", `${n}.webm`, T2, "webm")) },
  { key: "run_r1", label: "Review · correctness", role: "reviewer", at: T1 + 3_600_000, head: "84a7be0",
    files: [{ name: "REVIEW.md", versions: [{ id: "review", name: "REVIEW.md", contentType: "text/markdown", sizeBytes: 2_100, createdAt: T1 + 3_600_000, role: "reviewer", session: "Review · correctness", version: 1, description: "Two findings, both fixed" }] }] },
  { key: "run_t1", label: "Test", role: "qa_browser", at: T1, head: "84a7be0", supersededBy: `Test · ${groupTime(T2)}`,
    files: ["01-sign-in", "02-draft-saved", "03-publish", "04-signed-out"].map((n) => recording("t1", `${n}.mp4`, T1, "mp4")) },
];

function FilesDemo() {
  const [open, setOpen] = useState<string | null>(null);
  const [version, setVersion] = useState<string | undefined>(undefined);
  const shown = useMemo(() => GALLERY.find((f) => f.name === open), [open]);
  return (
    <>
      <FileGallery files={GALLERY} thumbnail={(v) => v.thumbnailId ? POSTER : undefined}
        onOpen={(f) => { setVersion(undefined); setOpen(f.name); }} onDownload={() => {}} onDownloadAll={() => {}} note="kept 90 days" />
      <FileViewer files={GALLERY} open={open} onOpenChange={(n) => { setVersion(undefined); setOpen(n); }} version={version} onVersionChange={setVersion}
        onDownload={() => {}} onCopy={() => {}} onOpenSession={() => {}}>
        {shown ? (
          <ArtifactPreview contentType={shown.versions[0]!.contentType} name={shown.name} text={"# Decision\n\nUse **visx**: it is small, typed, and composes."} />
        ) : null}
      </FileViewer>
    </>
  );
}

const SELECTOR_OPTIONS = [
  { id: "conductor", title: "Conductor", role: "conductor" as const, model: "claude-sonnet-5", status: "running" as const },
  { id: "review", title: "Review · correctness", role: "reviewer" as const, model: "claude-opus-5", status: "completed" as const },
];
function SelectorDemo({ empty = false }: { empty?: boolean }) {
  const [selected, setSelected] = useState(SELECTOR_OPTIONS[0]!);
  return <SessionHeader session={{ id: selected.id, role: selected.role, title: selected.title, status: selected.status, model: selected.model }}
    titleSelector={(title) => <SearchSelector title={title} label="Select session" placeholder="Find a session…"
      options={empty ? [] : SELECTOR_OPTIONS} optionKey={(o) => o.id} searchText={(o) => `${o.title} ${o.model} ${o.status}`}
      group={(o) => o.role === "conductor" ? "Conductor" : "Delivered automatically"} current={(o) => o.id === selected.id} onPick={setSelected}
      empty="No sessions yet" renderOption={(o) => <SessionItemContent avatar={<AgentAvatar role={o.role} size="lg" />}
        title={o.title} detail={o.model} trailing={<StatusMark status={o.status} />} />} />} />;
}

export function LiveSection({ mode }: { readonly mode: PaneMode }) {
  return (
    <Section id="live" title="Live work" intro="What an agent is doing to the code as it does it, the files it leaves, and what it cost.">
      <Block id="l-selector" title="Session title selector" note="The title alone opens the searchable list. Search role, model or status; arrows and Enter choose, Escape or outside press dismisses. Tab and focus restoration use Radix. The selected option is marked independently of keyboard focus. Resize for narrow states; both themes below are interactive.">
        <Panes mode={mode}><SelectorDemo /></Panes>
        <Panes mode={mode}><SelectorDemo empty /></Panes>
      </Block>
      <Block id="l-diff" title="LiveDiff" note="The agent's checkout against the commit it started from, as it changes. Files on the left with status and counts; each file's diff under a header that sticks. New lines flash and keep a mark down their side for a moment; the file they are in lights up. Follow the agent scrolls to the newest change; picking a file shows it alone and turns Follow off. Unified or Split; each file opens in the viewer. The last change carries the agent's face.">
        <Panes mode={mode}>
          <LiveDemo />
        </Panes>
        <div style={{ height: 8 }} />
        <Panes mode={mode}>
          <div style={{ height: 160, display: "flex" }}>
            <LiveDiff files={[]} base="0fff44b" emptyMessage="The agent has not changed anything yet." />
          </div>
        </Panes>
      </Block>
      <Block id="l-session" title="A session's bar and its rail" note="Under a session's header, one bar — no Servers: a run's servers are its task's tab — Conversation / Changes / Events as a small Segmented (Changes with its count and, while the agent changes files, the breathing dot; Events last, with its count), each view in the same place below it, and — on Changes — the diff's own controls after the switch (the LiveDiff demo above shows that row). Beside the conversation, the rail on the chrome shade: what the header does not say and, while the run is running, its lux terminal; the tools used; the files changed so far (each opens Changes on it alone). Narrower than about 820px the rail goes and the header keeps the terminal as an icon.">
        <Panes mode={mode}>
          <div style={{ display: "grid", gridTemplateColumns: "minmax(0, 1fr) 260px", height: 360 }}>
            <div>
              <SessionSwitch />
            </div>
            <SessionRail aria-label="This session">
              <SessionRailBlock label="Session">
                <SessionFacts facts={[{ label: "Model", value: "claude-sonnet-5", mono: true }, { label: "Agent", value: "opencode" }, { label: "Attempt", value: 1 }]} />
                <div style={{ display: "flex", marginTop: 8 }}><TerminalLink href="https://lux.example.com/runs/run_k3jq7x2mfa9vbn4z/terminal" /></div>
              </SessionRailBlock>
              <SessionRailBlock label="Tools used">
                <ToolUsage tools={[{ name: "Read", count: 9 }, { name: "Edit", count: 5 }, { name: "Bash", count: 4 }, { name: "dude update task (called)", count: 3 },
                  { name: "dude update task (completed)", count: 2 }, { name: "Write", count: 1 }]} />
                {/* Bare harness update_task calls pair with completed dude actions in the app. */}
                <span style={{ color: "var(--ds-color-text-muted)" }}>Harness calls include failures and may repeat dude's completed actions.</span>
              </SessionRailBlock>
              <SessionRailBlock label="Files changed" live>
                <ChangedFiles files={FILES.map((f) => ({ path: f.path, additions: f.additions, deletions: f.deletions }))} onOpen={() => {}} />
              </SessionRailBlock>
            </SessionRail>
          </div>
        </Panes>
      </Block>
      <Block id="l-files" title="FileGallery / FileViewer" note="Everything a task's sessions saved: images and video as a gallery, documents as rows, each with what its agent said it is for as a secondary line under its name when it said, each opening in the viewer with its versions down the side, prev/next on ← →, copy for text, and download — or all of them as a zip. HTML opens only in a sandboxed frame.">
        <Panes mode={mode}>
          <Col>
            <FilesDemo />
          </Col>
        </Panes>
      </Block>
      <Block id="l-files-grouped" title="FileGallery, grouped by Run" note="The same gallery, one section per Run, newest first: its label, when it started and the commit it tested. An earlier tester's recordings are superseded by the later tester's — folded under one line that says by which, one click to open. A reviewer's notes are grouped the same way and never superseded.">
        <Panes mode={mode}>
          <Col>
            <FileGallery data-testid="files-grouped-demo" controls={false} files={GROUPS.flatMap((g) => g.files)} groups={GROUPS}
              thumbnail={(v) => v.thumbnailId ? POSTER : undefined} onOpen={() => {}} onDownload={() => {}} />
          </Col>
        </Panes>
      </Block>
      <Block id="l-cost" title="Cost, both halves" note="A cost is a total; the hairline is the split, tokens then machine time, and the tooltip gives both.">
        <Panes mode={mode}>
          <Col>
            <Label>Tokens and machine time</Label>
            <Cost tokensUsd={0.62} machineUsd={0.25} tokens={412_000} machineMs={23 * 60_000} />
            <Label>Large</Label>
            <Cost tokensUsd={9.8} machineUsd={4.4} size="lg" />
          </Col>
        </Panes>
      </Block>
    </Section>
  );
}
