/**
 * Project settings → Servers: the project's server definitions (a table,
 * with a dialog to add or edit one), and how its branch previews run —
 * the image (from the library), the egress allowlist, how many secrets
 * they get, the idle timeout, who may open one, whether dude prepares a
 * task's preview when it opens the task's pull request — and the project's
 * secrets, given to previews and agent roles (ProjectSecrets.tsx).
 */

import { useCallback, useEffect, useRef, useState } from "react";
import { HostChips, ServerRecipeDialog, ServerRecipeTable, SettingRow, SettingSource, SettingsHeader, SettingsMeta, SettingsNote, SettingsSection } from "@dude/design-system/components";
import { formatTimestamp, Icon, PREVIEW_IDLE_TIMEOUT_DEFAULT_MINUTES } from "@dude/design-system";
import { Button, Callout, Dialog, EmptyState, FormActions, Input, RowMenu, Select, Spinner } from "@dude/design-system/primitives";
import { egressProblem, PREVIEW_WAKE_TIMEOUT_MAX_MINUTES, type MachineSizeWithUse, type ProjectSecret, type PreviewSettings, type Recipe, type RecipeInput } from "@dude/domain";
import type { ApiClient, ProjectDetail } from "../api/client.ts";
import { errorText, useSave } from "../hooks/useSave.tsx";
import { MachineSelect } from "./MachinesSettings.tsx";
import { canRunContainers, ImageField, imageWords, type ImageChoices } from "../images.tsx";
import { ProjectSecretsSection } from "./ProjectSecrets.tsx";
import { useOrgSecrets } from "./OrgSecrets.tsx";

const IDLE_TIMEOUTS = [5, 10, 15, 30, 60, 120, 240];
const WAKE_TIMEOUTS = Array.from({ length: PREVIEW_WAKE_TIMEOUT_MAX_MINUTES }, (_, i) =>
  ({ value: String(i + 1), label: i === 0 ? "1 minute" : `${i + 1} minutes` }));

export function ServersSettingsPage({ client, project, canEdit, orgName, sizes, onCount, images, onManageImages, onManageOrgSecrets }: {
  client: ApiClient;
  project: ProjectDetail;
  canEdit: boolean;
  orgName: string;
  /** The organisation's sizes, as the settings screen loaded them; null while loading. */
  sizes: readonly MachineSizeWithUse[] | null;
  onCount?: ((n: number) => void) | undefined;
  /** The organisation's images, as the settings screen loaded them. */
  images: ImageChoices;
  onManageImages?: (() => void) | undefined;
  /** Open Organisation settings → Secrets, where the inherited rows change. */
  onManageOrgSecrets?: (() => void) | undefined;
}) {
  const [recipes, setRecipes] = useState<Recipe[] | null>(null);
  const [previews, setPreviews] = useState<PreviewSettings | null>(null);
  const [secrets, setSecrets] = useState<ProjectSecret[] | null>(null);
  const org = useOrgSecrets(client, project.organizationId);
  const [problem, setProblem] = useState<string | null>(null);
  const [editing, setEditing] = useState<Recipe | "new" | null>(null);
  const [removing, setRemoving] = useState<Recipe | null>(null);
  const { busy, problem: saveProblem, save, clear } = useSave();
  // The preview settings save apart from the definitions, so a refusal shows by them.
  const previewSave = useSave();
  const [previewRound, setPreviewRound] = useState(0);
  const addButton = useRef<HTMLButtonElement>(null);
  const defaultSize = sizes?.find((s) => s.isDefault) ?? null;
  const runtime = imageWords(images.images, project.runtimeImageId);

  const latest = useRef(0);
  const load = useCallback(async () => {
    const mine = ++latest.current;
    try {
      const [fresh, kept] = await Promise.all([client.projectServers(project.id), client.projectSecrets(project.id)]);
      if (mine !== latest.current) return;
      setRecipes(fresh.servers);
      setPreviews(fresh.previews);
      setSecrets(kept.secrets);
      setProblem(null);
      onCount?.(fresh.servers.length);
    } catch (err) {
      if (mine === latest.current) setProblem(errorText(err));
    }
  }, [client, project.id, onCount]);
  useEffect(() => {
    void load();
  }, [load]);

  if (!recipes || !previews || !secrets) return <div className="centered">{problem ?? <Spinner label="Loading…" />}</div>;

  const repository = project.repositories[0]?.name ?? null;
  const last = [...recipes].sort((a, b) => b.updatedAt.localeCompare(a.updatedAt))[0];
  const saveRecipe = (name: string, recipe: RecipeInput) =>
    void save(() => client.putProjectServer(project.id, name, recipe), () => {
      setEditing(null);
      void load();
    }, `Server ${recipe.name} saved`);
  const savePreviews = (patch: Partial<PreviewSettings>, done: string) => {
    // Shown at once; put back from the server if it refuses, and the
    // fields start over from what it says.
    const next = { ...previews, ...patch };
    setPreviews(next);
    void previewSave.save(() => client.updatePreviewSettings(project.id, next), undefined, done)
      .then(() => load())
      .then(() => setPreviewRound((n) => n + 1));
  };

  return (
    <>
      <SettingsHeader title="Servers" description="What a run can serve. Each server is a port lux exposes at its own URL, with the command that starts it. People start them in a task, and a branch preview starts the ones marked to." />
      <SettingsNote icon="globe">
        Every server gets <span className="ds-mono">https://&lt;name&gt;-&lt;run&gt;.&lt;preview domain&gt;</span>, behind your sign-in. Servers stop when a run pauses or moves host; a person starts them again.
      </SettingsNote>
      {problem ? <Callout tone="danger">{problem}</Callout> : null}

      <SettingsSection title="Definitions" id="definitions" data-testid="server-recipes"
        actions={last?.updatedBy ? <SettingsMeta>Last changed by {last.updatedBy.name} · {formatTimestamp(last.updatedAt, "relative")}</SettingsMeta> : undefined}>
        {recipes.length === 0 ? (
          <EmptyState compact icon="globe" title="No servers yet"
            description="A server is a port and the command that starts it. Once defined, anyone can start it in a task, or preview a branch with it."
            action={canEdit ? <Button variant="secondary" leadingIcon="plus" onClick={() => setEditing("new")} data-testid="add-server-recipe">Add server</Button> : undefined} />
        ) : (
          <>
            <ServerRecipeTable recipes={recipes} menu={canEdit ? (r) => (
              <RowMenu size="sm" label={`Actions for ${r.name}`} items={[
                { id: "edit", label: "Edit", icon: "edit", onSelect: () => setEditing(r) },
                { kind: "separator" },
                { id: "remove", label: "Remove", tone: "danger", onSelect: () => setRemoving(r) },
              ]} />
            ) : undefined} />
            {canEdit ? (
              <FormActions>
                <Button ref={addButton} variant="secondary" leadingIcon="plus" onClick={() => setEditing("new")} data-testid="add-server-recipe">Add server</Button>
              </FormActions>
            ) : null}
          </>
        )}
        {saveProblem && !editing && !removing ? <Callout tone="danger">{saveProblem}</Callout> : null}
      </SettingsSection>

      <SettingsSection title="Branch previews" data-testid="preview-settings">
        {recipes.length === 0 ? <Callout tone="neutral">Previewing a branch needs at least one server. Add one above.</Callout> : null}
        {previewSave.problem ? <Callout tone="danger">{previewSave.problem}</Callout> : null}
        <SettingRow label="Automatic task previews" htmlFor="auto-task-preview" data-testid="auto-task-preview-row"
          help={<>
            Prepare a task’s preview when the task’s pull request opens or reopens. It starts only when someone opens it. A task can say otherwise.
            {previews.autoTaskPreview && !recipes.some((r) => r.autostartInPreviews) ? (
              <span className="autoPreviewHint" data-testid="auto-task-preview-hint">
                {recipes.length === 0 ? "Add a server that starts in previews; until then no preview is prepared. " : "Choose a server to start in previews; until then no preview is prepared. "}
                <a href="#definitions" onClick={(e) => {
                  e.preventDefault();
                  document.getElementById("definitions")?.scrollIntoView({ block: "center", behavior: "smooth" });
                }}>Definitions</a>
              </span>
            ) : null}
          </>}>
          <Select id="auto-task-preview" aria-label="Automatic task previews" value={previews.autoTaskPreview ? "on" : "off"}
            disabled={!canEdit || previewSave.busy}
            onValueChange={(v) => savePreviews({ autoTaskPreview: v === "on" }, v === "on" ? "Automatic task previews on" : "Automatic task previews off")}
            options={[
              { value: "off", label: "Off", description: "Default · no automatic preparation" },
              { value: "on", label: "On", description: "Prepare a sleeping task preview on pull request open or reopen" },
            ]} />
        </SettingRow>
        <SettingRow label="Machine" help="The size a preview runs on: one run with every server that starts in previews." htmlFor="preview-machine" data-testid="preview-machine-row"
          source={previews.machineSize && sizes?.some((s) => s.id === previews.machineSize)
            ? <SettingSource source="project" from={orgName} inherited={defaultSize ? `default size, ${defaultSize.name}` : "default size"}
                onReset={canEdit ? () => savePreviews({ machineSize: null }, "Machine reset") : undefined} />
            : <SettingSource source="organization" from={`${orgName}’s default size`} />}>
          {sizes ? (
            <MachineSelect id="preview-machine" testId="preview-machine" sizes={sizes} value={previews.machineSize} inherited={defaultSize}
              inheritLabel={`${orgName}’s default`} inheritDescription="Follows whichever size is the default"
              footer={`Sizes are ${orgName}’s.`} disabled={!canEdit || previewSave.busy}
              onChange={(machineSize) => savePreviews({ machineSize }, machineSize ? "Machine saved" : "Machine reset")} />
          ) : null}
        </SettingRow>
        <SettingsNote icon="info">
          A preview is one run with every server that starts in previews. Servers someone starts from a session run inside that agent’s machine instead, sharing its CPUs and memory.
        </SettingsNote>
        <SettingRow label="Image" help="What a preview run starts in. The project’s runtime image unless changed here." data-testid="preview-image-row"
          source={previews.imageId === null ? <SettingSource source="organization" from="the project’s runtime image" /> : <SettingSource source="project" from="the project’s runtime image" onReset={canEdit ? () => savePreviews({ imageId: null }, "Image reset") : undefined} />}>
          <ImageField key={previewRound} testId="preview-image" label="Preview image" images={images.images} value={previews.imageId} orgName={orgName}
            allowNone="The project’s runtime image" noneLabel={runtime ? `The project’s runtime image · ${runtime}` : "The project’s runtime image"}
            legacy={previews.image} shadowedBy={runtime ?? imageWords(images.images, images.defaultImageId)}
            disabled={!canEdit || previewSave.busy} onManage={onManageImages}
            onChange={(imageId) => savePreviews({ imageId }, imageId ? "Image saved" : "Image reset")}
            onClearLegacy={() => savePreviews({ image: null }, "Typed image cleared")} />
        </SettingRow>
        <SettingRow label="Disposable engine storage" htmlFor="preview-disposable-engine-store" help={<>
          For previews that can run containers. With this on, any wake may find an empty engine cache and rebuild containers like a first start, so the Wake timeout may need raising. Docker-managed volumes and writable layers are not durable. Explicitly persist anything needed across wakes on <code>/workspace</code>.
          This only applies to new or replacement Runs; existing Runs are not recreated or converted.
        </>}>
          <Select id="preview-disposable-engine-store" aria-label="Disposable engine storage" value={previews.disposableEngineStore ? "on" : "off"}
            disabled={!canEdit || previewSave.busy}
            onValueChange={(v) => savePreviews({ disposableEngineStore: v === "on" }, "Preview engine storage saved")}
            options={[
              { value: "off", label: "Off", description: "Default · snapshot engine storage" },
              { value: "on", label: "On", description: "Use a disposable cache that may be empty on wake" },
            ]} />
        </SettingRow>
        {canRunContainers(images.images, previews.imageId ?? project.runtimeImageId ?? images.defaultImageId) && !previews.disposableEngineStore ? (
          <div data-testid="preview-containers-note">
            <SettingsNote icon="cube">
              This image can run containers. A preview keeps its containers while it sleeps, so it wakes in seconds instead of rebuilding them. Sleeping takes longer and stores the containers’ images and data.
            </SettingsNote>
          </div>
        ) : null}
        <SettingRow label="Egress allowlist" help="Hosts a preview run may reach, beyond the repository. Everything else is refused; * allows anywhere.">
          <HostChips hosts={previews.egress} validate={egressProblem} disabled={!canEdit || previewSave.busy} onChange={(egress) => savePreviews({ egress }, "Allowlist saved")} data-testid="preview-egress" />
        </SettingRow>
        <SettingRow label="Secrets" help="Project secrets given to previews reach their servers and setup scripts." data-testid="preview-secrets">
          <span className="previewSecretsCount">
            {secrets.filter((s) => s.recipients.includes("previews")).length} reach previews{" "}
            <a href="#secrets" onClick={(e) => {
              e.preventDefault();
              document.getElementById("secrets")?.scrollIntoView({ block: "center", behavior: "smooth" });
            }}>Manage</a>
          </span>
        </SettingRow>
        <SettingRow label="Idle timeout" help="With no request for this long, the preview run is parked. Starting a server wakes it."
          source={previews.idleTimeoutMinutes !== PREVIEW_IDLE_TIMEOUT_DEFAULT_MINUTES
            ? <SettingSource source="project" from={orgName} inherited={`${PREVIEW_IDLE_TIMEOUT_DEFAULT_MINUTES} minutes`} onReset={canEdit ? () => savePreviews({ idleTimeoutMinutes: PREVIEW_IDLE_TIMEOUT_DEFAULT_MINUTES }, "Idle timeout reset") : undefined} />
            : undefined}>
          <Select aria-label="Idle timeout" value={String(previews.idleTimeoutMinutes)} disabled={!canEdit || previewSave.busy}
            onValueChange={(v) => savePreviews({ idleTimeoutMinutes: Number(v) }, "Idle timeout saved")}
            options={[...new Set([...IDLE_TIMEOUTS, previews.idleTimeoutMinutes])].sort((a, b) => a - b).map((m) => ({ value: String(m), label: m < 60 ? `${m} minutes` : m === 60 ? "1 hour" : `${m / 60} hours` }))} />
        </SettingRow>
        {([
          ["firstWakeTimeoutMinutes", "First wake timeout", "How long lux waits until this preview has served once. Its first start may build images; default 15 minutes."],
          ["wakeTimeoutMinutes", "Wake timeout", "How long lux waits on every later wake; default 5 minutes. With disposable engine storage on, a wake may rebuild containers rather than restore them from a snapshot. A shorter timeout waits until an open wake is over."],
        ] as const).map(([field, label, help]) => (
          <SettingRow key={field} label={label} help={help}>
            <Select aria-label={label} value={String(previews[field])} disabled={!canEdit || previewSave.busy}
              onValueChange={(v) => savePreviews({ [field]: Number(v) }, `${label} saved`)}
              options={WAKE_TIMEOUTS} />
          </SettingRow>
        ))}
        <SettingRow label="Access" help="Who can open a preview.">
          <span className="previewAccess"><Icon name="human" size={14} />Visitors sign in the way they sign in to lux. Nothing is public.</span>
        </SettingRow>
      </SettingsSection>

      <ProjectSecretsSection client={client} projectId={project.id} secrets={secrets} recipes={recipes}
        canEdit={canEdit} onChanged={() => void load()}
        inherited={org.secrets ? { orgName, secrets: org.secrets, onManage: onManageOrgSecrets } : undefined} />

      {editing ? (
        <ServerRecipeDialog
          open
          onOpenChange={(open) => {
            if (!open) {
              setEditing(null);
              clear();
            }
          }}
          existing={editing === "new" ? null : editing}
          repository={repository}
          busy={busy}
          problem={saveProblem}
          onSubmit={(recipe) => saveRecipe(editing === "new" ? recipe.name : editing.name, recipe)}
        />
      ) : null}
      <Dialog
        open={removing !== null}
        onOpenChange={(open) => !open && setRemoving(null)}
        tone="danger"
        size="sm"
        title={`Remove ${removing?.name ?? ""}?`}
        description="Runs that already have it keep it; a preview at its own URL drops it when it next wakes."
        footer={
          <>
            <Button variant="quiet" onClick={() => setRemoving(null)}>Cancel</Button>
            <Button variant="danger" solid disabled={busy} data-testid="remove-server-recipe" onClick={() => {
              const r = removing!;
              setRemoving(null);
              void save(() => client.removeProjectServer(project.id, r.name), () => {
                void load();
                addButton.current?.focus();
              }, `${r.name} removed`);
            }}>
              Remove
            </Button>
          </>
        }
      />
    </>
  );
}
