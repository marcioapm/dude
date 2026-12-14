import { afterEach, expect, test } from "bun:test";
import { ToastProvider, TooltipProvider } from "@dude/design-system/primitives";
import { type PreviewSettings } from "@dude/domain";
import { mount, click, until } from "./dom.ts";
import { accessibleName, allByRole, byRole } from "../../../packages/design-system/test/queries.ts";
import { FixtureClient } from "../src/fixtures/client.ts";
import { PROJECT } from "../src/fixtures/data.ts";
import { ProjectSettingsScreen } from "../src/screens/ProjectSettingsScreen.tsx";

let unmount: (() => Promise<void>) | undefined;
afterEach(async () => { await unmount?.(); document.body.innerHTML = ""; });

class Recording extends FixtureClient {
  saved: PreviewSettings[] = [];
  override async updatePreviewSettings(id: string, settings: PreviewSettings) {
    this.saved.push(settings);
    return super.updatePreviewSettings(id, settings);
  }
}

test("preview form shows both defaults and saves each timeout without replacing the other", async () => {
  const client = new Recording("a");
  const mounted = await mount(<TooltipProvider><ToastProvider>
    <ProjectSettingsScreen client={client} projectId={PROJECT.id} projects={[]} admin page="servers"
      onPage={() => {}} onChanged={() => {}} onBack={() => {}} onOrganization={() => {}} />
  </ToastProvider></TooltipProvider>);
  unmount = mounted.unmount;
  const page = await until(() => mounted.container.querySelector<HTMLElement>("[data-testid=preview-settings]"), "previews");
  expect(byRole(page, "combobox", "First wake timeout").textContent).toBe("15 minutes");
  expect(byRole(page, "combobox", "Wake timeout").textContent).toBe("5 minutes");
  // Each offers every minute the settings take, 1 to 120; the bounds are saved.
  const minutes = Array.from({ length: 120 }, (_, i) => (i === 0 ? "1 minute" : `${i + 1} minutes`));
  for (const [label, pick] of [["First wake timeout", "120 minutes"], ["Wake timeout", "1 minute"]] as const) {
    await click(byRole(page, "combobox", label));
    const options = await until(() => {
      const all = allByRole(document.body, "option");
      return all.length ? all : undefined;
    }, "options");
    expect(options.map(accessibleName)).toEqual(minutes);
    await click(byRole(document.body, "option", pick));
    await until(() => byRole(page, "combobox", label).textContent === pick && !byRole<HTMLButtonElement>(page, "combobox", label).disabled, "saved");
  }
  expect(client.saved.map(s => [s.firstWakeTimeoutMinutes, s.wakeTimeoutMinutes])).toEqual([[120, 5], [120, 1]]);
});

// One container-capable image, the organization's default, so previews run in it.
class WithContainerImage extends Recording {
  override imageChoices() {
    return Promise.resolve({
      images: [{ id: "img-docker", name: "docker-base", description: "", version: 1, isDefault: true, archived: false, canRunContainers: true, status: null }],
      defaultImageId: "img-docker",
    });
  }
}

test("disposable engine storage is off by default and can be enabled and disabled", async () => {
  const client = new WithContainerImage("a");
  const mounted = await mount(<TooltipProvider><ToastProvider>
    <ProjectSettingsScreen client={client} projectId={PROJECT.id} projects={[]} admin page="servers"
      onPage={() => {}} onChanged={() => {}} onBack={() => {}} onOrganization={() => {}} />
  </ToastProvider></TooltipProvider>);
  unmount = mounted.unmount;
  const page = await until(() => mounted.container.querySelector<HTMLElement>("[data-testid=preview-settings]"), "previews");
  const field = () => byRole<HTMLButtonElement>(page, "combobox", "Disposable engine storage");
  expect(field().textContent).toBe("Off");
  expect(page.textContent).toContain("Docker-managed volumes and writable layers are not durable");
  expect(page.textContent).toContain("persist anything needed across wakes on /workspace");
  expect(page.textContent).toContain("only applies to new or replacement Runs");
  const note = () => page.querySelector("[data-testid=preview-containers-note]");
  const keepsContainers = "A preview keeps its containers while it sleeps";
  expect((await until(note, "containers note")).textContent).toContain(keepsContainers);
  for (const pick of ["On", "Off"]) {
    await click(field());
    const option = await until(() => allByRole(document.body, "option").find((o) => accessibleName(o) === pick), pick);
    await click(option);
    await until(() => field().textContent === pick && !field().disabled, "saved");
    if (pick === "On") expect(page.textContent).not.toContain(keepsContainers);
    else expect(page.textContent).toContain(keepsContainers);
  }
  expect(client.saved.map(s => s.disposableEngineStore)).toEqual([true, false]);
});
