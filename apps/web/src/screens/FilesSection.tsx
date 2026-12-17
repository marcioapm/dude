/**
 * A task's files: everything its sessions saved — notes, a design, a
 * report, screenshots, a recording — as a gallery of pictures and a list
 * of documents, each opening in a viewer with its versions, and all of
 * them downloadable at once as a zip.
 *
 * Bytes are read only when something is shown or downloaded, with the key
 * in a header: what the page shows is a blob URL it made, so no link
 * carries a credential. A page an agent wrote (HTML) is shown only in a
 * sandboxed frame — no scripts, an opaque origin — and the server serves
 * it sandboxed as well.
 */

import { useEffect, useMemo, useRef, useState } from "react";
import { ArtifactPreview, FileGallery, FileViewer, artifactKind, groupTime, PageWithRail, PageRail, PageRailBlock, FacetList } from "@dude/design-system/components";
import { formatBytes, shortId } from "@dude/design-system";
import { zipSync } from "fflate";
import type { FileGroup, FileVersion, GalleryFile } from "@dude/design-system/components";
import { Button, EmptyState, useToast } from "@dude/design-system/primitives";
import { DEFAULT_RUN_ROLE, runLabel, type AgentRole, type Run } from "@dude/domain";
import type { ApiClient, Artifact } from "../api/client.ts";
import { errorText } from "../hooks/useSave.tsx";
import { inFacet } from "./facets.ts";

/** Past this, a text file is downloaded rather than shown: the tab would not survive it. */
const PREVIEW_LIMIT = 2 * 1024 * 1024;
/**
 * Video and pages are shown from a blob — the content needs the key, which
 * a <video src> cannot send — so the whole file is read first. Past this
 * it is downloaded instead of held in the tab.
 */
const MEDIA_LIMIT = 64 * 1024 * 1024;

/** The API lists every version, newest first: one file per name, its versions in that order. */
export function filesOf(artifacts: readonly Artifact[]): GalleryFile[] {
  const byName = new Map<string, FileVersion[]>();
  for (const a of artifacts) {
    const v: FileVersion = {
      id: a.id, name: a.name, contentType: a.contentType, sizeBytes: a.sizeBytes, createdAt: a.createdAt,
      role: a.role ?? DEFAULT_RUN_ROLE, session: runLabel(a), version: a.version, description: a.description,
      ...(a.thumbnailId ? { thumbnailId: a.thumbnailId } : {}),
    };
    const versions = byName.get(a.name);
    if (versions) versions.push(v);
    else byName.set(a.name, [v]);
  }
  return [...byName.entries()].map(([name, versions]) => ({ name, versions }));
}

/**
 * Roles whose files are evidence of the code at one commit: a later Run of
 * the role re-checks a newer head, so the earlier one's files are out of
 * date. Notes, reviews and designs are never superseded.
 */
export const EVIDENCE_ROLES: ReadonlySet<AgentRole> = new Set(["qa_browser"]);

/** The commit a Run worked from: the one repository's short sha, or each named. */
export function headOf(run: Pick<Run, "baseRefs"> | undefined): string | undefined {
  const refs = Object.entries(run?.baseRefs ?? {}).sort(([a], [b]) => a.localeCompare(b));
  if (refs.length === 0) return undefined;
  if (refs.length === 1) return shortId(refs[0]![1], 7);
  return refs.map(([repo, sha]) => `${repo} ${shortId(sha, 7)}`).join(" · ");
}

/**
 * The files by the Run that saved them, newest Run first, each Run's files
 * by name with that Run's versions. Within an evidence role, every Run but
 * the newest is superseded by the one after it. Files of a Run the page does
 * not know (or none) are one group of their own, labelled from the files.
 */
export function groupsOf(artifacts: readonly Artifact[], runs: readonly Run[]): FileGroup[] {
  const byRun = new Map<string, Artifact[]>();
  for (const a of artifacts) {
    const key = a.runId ?? "";
    const mine = byRun.get(key);
    if (mine) mine.push(a);
    else byRun.set(key, [a]);
  }
  const known = new Map(runs.map((r) => [r.id, r]));
  const groups = [...byRun.entries()].map(([key, mine]) => {
    const run = known.get(key);
    const first = mine.reduce((a, b) => (b.createdAt < a.createdAt ? b : a));
    const at = run?.startedAt ?? run?.createdAt ?? first.createdAt;
    const head = headOf(run);
    return {
      key: key || "unknown", label: runLabel(run ?? first), role: run?.role ?? first.role ?? DEFAULT_RUN_ROLE, at,
      ...(head ? { head } : {}), files: filesOf(mine),
    };
  }).sort((a, b) => Date.parse(b.at) - Date.parse(a.at) || b.key.localeCompare(a.key));
  // Newest first, so each evidence Run's replacement is the last one seen of its role.
  const newer = new Map<AgentRole, (typeof groups)[number]>();
  return groups.map((g): FileGroup => {
    if (!EVIDENCE_ROLES.has(g.role)) return g;
    const by = newer.get(g.role);
    newer.set(g.role, g);
    return by ? { ...g, supersededBy: `${by.label} · ${groupTime(by.at)}` } : g;
  });
}

/**
 * The groups with only the files the facets leave, and no group left empty.
 * A group's file is judged by that Run's own version: its files are that
 * Run's publisher's, which is what grouping by Run means.
 */
export function filterGroups(groups: readonly FileGroup[], kinds: readonly string[], sources: readonly string[]): FileGroup[] {
  return groups.map((g) => ({ ...g, files: g.files.filter((f) => inFacet(kinds, fileKindFacet(f)) && inFacet(sources, sourceOf(f))) }))
    .filter((g) => g.files.length > 0);
}

/**
 * Every name the groups show, with every version they show of it, in the
 * by-name list's order (newest first): what the viewer opens (a card opens
 * its own group's version), and whose latest the zip and the total take.
 */
export function shownFiles(files: readonly GalleryFile[], groups: readonly FileGroup[]): GalleryFile[] {
  const ids = new Set(groups.flatMap((g) => g.files.flatMap((f) => f.versions.map((v) => v.id))));
  return files.map((f) => ({ ...f, versions: f.versions.filter((v) => ids.has(v.id)) })).filter((f) => f.versions.length > 0);
}

/**
 * A facet's options counted by the same rule as what is shown: one per name
 * a group's file of that value has, so choosing an option alone shows as
 * many names as its count (a name two publishers wrote counts under each).
 */
export function facetCounts<O extends { readonly value: string }>(options: readonly O[], groups: readonly FileGroup[], valueOf: (f: GalleryFile) => string): (O & { count: number })[] {
  const names = new Map<string, Set<string>>();
  for (const g of groups) for (const f of g.files) {
    const value = valueOf(f);
    names.set(value, (names.get(value) ?? new Set()).add(f.name));
  }
  return options.map((option) => ({ ...option, count: names.get(option.value)?.size ?? 0 }));
}

/** The publishers a facet offers: every Run label that saved a file. */
export function sourcesOf(groups: readonly FileGroup[]): string[] {
  return [...new Set(groups.flatMap((g) => g.files.map(sourceOf)))];
}

/** Save a blob as a file, from a URL the page made. */
export function save(blob: Blob, name: string) {
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = name;
  a.click();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

export const fileKindFacet = (f: GalleryFile) => ["image", "video"].includes(artifactKind(f.versions[0]!.contentType, f.name)) ? "media" : "documents";
const sourceOf = (f: GalleryFile) => f.versions[0]!.session;

export async function displayedFilesZip(client: Pick<ApiClient, "artifactContent">, files: readonly GalleryFile[]): Promise<Blob> {
  const entries = await Promise.all(files.map(async (f) => [f.name, new Uint8Array(await (await client.artifactContent(f.versions[0]!.id)).arrayBuffer())] as const));
  return new Blob([zipSync(Object.fromEntries(entries), { level: 0 })], { type: "application/zip" });
}

export function FilesSection({ client, taskId, taskKey, artifacts, runs = [], onOpenRun }: {
  client: ApiClient;
  taskId: string;
  /** Names the zip. */
  taskKey?: string | undefined;
  artifacts: readonly Artifact[];
  /** The task's Runs: when each started and the commit it worked from, for the groups' headers. */
  runs?: readonly Run[] | undefined;
  onOpenRun: (runId: string) => void;
}) {
  const { toast } = useToast();
  const files = useMemo(() => filesOf(artifacts), [artifacts]);
  const groups = useMemo(() => groupsOf(artifacts, runs), [artifacts, runs]);
  const [open, setOpen] = useState<string | null>(null);
  // The version opened: a card in an earlier Run's group opens that Run's.
  const [version, setVersion] = useState<string | undefined>(undefined);
  const fail = (err: unknown) => toast({ title: errorText(err), tone: "danger" });
  const download = useDownload(client);
  const [kinds, setKinds] = useState<string[]>([]);
  const [sources, setSources] = useState<string[]>([]);
  const [zipping, setZipping] = useState(false);
  const shownGroups = useMemo(() => filterGroups(groups, kinds, sources), [groups, kinds, sources]);
  const displayed = useMemo(() => shownFiles(files, shownGroups), [files, shownGroups]);
  const total = displayed.reduce((n, f) => n + f.versions[0]!.sizeBytes, 0);
  // Every group's files: an earlier Run's card pictures its own version, and a facet change re-reads nothing.
  const thumbnails = useThumbnails(client, groups.flatMap((g) => g.files));
  return (
    <PageWithRail data-testid="files" rail={<PageRail aria-label="File filters and downloads">
      <PageRailBlock label="Kind"><FacetList label="File kind" value={kinds} onValueChange={setKinds}
        options={facetCounts([{ value: "documents", label: "Documents" }, { value: "media", label: "Images & video" }], groups, fileKindFacet)} /></PageRailBlock>
      <PageRailBlock label="Published by"><FacetList label="File source" value={sources} onValueChange={setSources}
        options={facetCounts(sourcesOf(groups).map((s) => ({ value: s, label: s })), groups, sourceOf)} /></PageRailBlock>
      <PageRailBlock label="Scope"><span className="muted">Files and counts belong to the attempt selected in the task header. No selections means all files in that attempt.</span></PageRailBlock>
      <PageRailBlock label="Download"><Button size="sm" variant="secondary" data-testid="download-all" disabled={zipping || !displayed.length}
        onClick={() => { setZipping(true); void displayedFilesZip(client, displayed).then((b) => save(b, `${taskKey ?? taskId}-files.zip`), fail).finally(() => setZipping(false)); }}>
        {zipping ? "Preparing…" : `Download all · ${formatBytes(total)}`}</Button><p className="muted">One ZIP of every file shown, latest versions only.</p></PageRailBlock>
    </PageRail>}>
      <div className="taskPane">
      {shownGroups.length ? <FileGallery
        controls={false}
        files={displayed}
        groups={shownGroups}
        thumbnail={(v) => thumbnails.get(v.id)}
        onOpen={(f) => { setOpen(f.name); setVersion(f.versions[0]!.id); }}
        onDownload={download}
      /> : <EmptyState compact icon="file" title="No matching files" description="Clear a kind or publisher filter to show more files." />}
      <ArtifactViewer client={client} files={displayed} open={open} onOpenChange={setOpen} version={version} onVersionChange={setVersion} onOpenSession={(v) => {
        const a = artifacts.find((x) => x.id === v.id);
        if (a?.runId) onOpenRun(a.runId);
      }} />
      </div>
    </PageWithRail>
  );
}

/** Downloading one version: its bytes read with the key, saved under its own name. */
function useDownload(client: ApiClient): (v: FileVersion) => void {
  const { toast } = useToast();
  return (v) => void client.artifactContent(v.id).then((b) => save(b, v.name.split("/").pop() ?? v.name),
    (err: unknown) => toast({ title: errorText(err), tone: "danger" }));
}

/**
 * The viewer over a set of files, open on one by name: its content read
 * when shown, its versions, copy and download. A task's Files and a
 * brainstorm session's rail open the same one.
 */
export function ArtifactViewer({ client, files, open, onOpenChange, onOpenSession, version: given, onVersionChange }: {
  client: ApiClient;
  files: readonly GalleryFile[];
  open: string | null;
  onOpenChange: (name: string | null) => void;
  /** Go to the agent session that made it; absent where there is none to go to. */
  onOpenSession?: ((v: FileVersion) => void) | undefined;
  /** The version shown, when the host picks it (a card of an earlier Run opens its own); the latest otherwise. */
  version?: string | undefined;
  onVersionChange?: ((id: string | undefined) => void) | undefined;
}) {
  const { toast } = useToast();
  const [own, setOwn] = useState<string | undefined>(undefined);
  const version = onVersionChange ? given : own;
  const setVersion = onVersionChange ?? setOwn;
  const fail = (err: unknown) => toast({ title: errorText(err), tone: "danger" });
  const download = useDownload(client);
  const file = files.find((f) => f.name === open);
  const shown = file ? (file.versions.find((v) => v.id === version) ?? file.versions[0]!) : undefined;
  return (
    <FileViewer
      files={files}
      open={open}
      onOpenChange={(name) => {
        setVersion(undefined);
        onOpenChange(name);
      }}
      version={version}
      onVersionChange={setVersion}
      onDownload={download}
      onCopy={(v) => void client.artifactContent(v.id).then((b) => b.text()).then((t) => navigator.clipboard.writeText(t))
        .then(() => toast({ title: `Copied ${v.name}` }), fail)}
      onOpenSession={onOpenSession}
    >
      {shown ? <Content key={shown.id} client={client} version={shown} /> : null}
    </FileViewer>
  );
}

/**
 * Pictures for the gallery's cards, by each file's latest version: the
 * thumbnail dude publish made when there is one (an image's or a video's),
 * else a small enough image itself. Each read once, when it appears, and
 * freed when it goes — a new screenshot does not read the others again.
 */
function useThumbnails(client: ApiClient, files: readonly GalleryFile[]): Map<string, string> {
  // The artifact each card's picture is read from, by its version's id.
  const sources = new Map(files.map((f) => f.versions[0]!).flatMap((v): Array<[string, string]> => {
    if (v.thumbnailId) return [[v.id, v.thumbnailId]];
    return artifactKind(v.contentType, v.name) === "image" && v.sizeBytes <= PREVIEW_LIMIT ? [[v.id, v.id]] : [];
  }));
  const ids = [...new Set(sources.values())].sort().join(",");
  // Blob URLs by the artifact read.
  const [urls, setUrls] = useState(new Map<string, string>());
  const made = useRef(new Map<string, string>());
  useEffect(() => {
    const wanted = new Set(ids ? ids.split(",") : []);
    for (const [id, url] of made.current) {
      if (!wanted.has(id)) {
        URL.revokeObjectURL(url);
        made.current.delete(id);
      }
    }
    setUrls(new Map(made.current));
    let current = true;
    for (const id of wanted) {
      if (made.current.has(id)) continue;
      void client.artifactContent(id).then((b) => {
        if (!current) return;
        made.current.set(id, URL.createObjectURL(b));
        setUrls(new Map(made.current));
      }, () => undefined);
    }
    return () => {
      current = false;
    };
  }, [client, ids]);
  // Freed with the gallery.
  useEffect(() => () => made.current.forEach((u) => URL.revokeObjectURL(u)), []);
  return new Map([...sources].flatMap(([version, source]): Array<[string, string]> => {
    const url = urls.get(source);
    return url ? [[version, url]] : [];
  }));
}

/** One version's content, read when it is shown. */
function Content({ client, version }: { client: ApiClient; version: FileVersion }) {
  const kind = artifactKind(version.contentType, version.name);
  const byUrl = kind === "image" || kind === "video" || kind === "html";
  const previewable = kind !== "other" && version.sizeBytes <= (byUrl ? MEDIA_LIMIT : PREVIEW_LIMIT);
  const [content, setContent] = useState<{ text?: string; url?: string; error?: string } | null>(null);
  useEffect(() => {
    if (!previewable) return;
    let current = true;
    let url: string | undefined;
    void client.artifactContent(version.id, kind === "html").then(
      async (blob) => {
        if (!current) return;
        if (byUrl) {
          url = URL.createObjectURL(blob);
          setContent({ url });
        } else {
          const text = await blob.text();
          if (current) setContent({ text });
        }
      },
      (err: unknown) => current && setContent({ error: errorText(err) }),
    );
    return () => {
      current = false;
      if (url) URL.revokeObjectURL(url);
    };
  }, [client, version.id, kind, byUrl, previewable]);
  return (
    <ArtifactPreview
      data-testid="file-content"
      contentType={version.contentType}
      name={version.name}
      maxHeight={100_000}
      tooLarge={kind !== "other" && !previewable}
      loading={previewable && content === null}
      {...(content?.text !== undefined ? { text: content.text } : {})}
      {...(content?.url ? { url: content.url } : {})}
      {...(content?.error ? { error: content.error } : {})}
    />
  );
}
