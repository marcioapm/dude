/**
 * The pull request panel's list of checks, mounted: eight rows, the rest
 * opened in place behind "Show N more" and folded back with "Show fewer".
 */

import { afterEach, describe, expect, test } from "bun:test";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { CHECK_ROWS_SHOWN, PullRequestPanel } from "../src/components/PullRequestPanel.tsx";

let root: Root | null = null;
let host: HTMLElement | null = null;
afterEach(async () => {
  await act(async () => root?.unmount());
  host?.remove();
  root = host = null;
});

const done = (name: string, conclusion: string) => ({ name, status: "completed", conclusion });

describe("PullRequestPanel checks, mounted", () => {
  test("Show N more opens every check that ran in place, still worst first; Show fewer folds it back", async () => {
    const checks = [
      ...Array.from({ length: 4 }, (_, i) => done(`skip-${i}`, "skipped")),
      ...Array.from({ length: 12 }, (_, i) => done(`ok-${i}`, "success")),
      done("lint", "failure"),
    ];
    host = document.createElement("div");
    document.body.append(host);
    root = createRoot(host);
    await act(async () => root!.render(<PullRequestPanel pr={{ number: 9, url: "#", title: "t", repositoryName: "r", state: "open", review: "pending", checks }} />));
    const names = () => [...host!.querySelectorAll("li[data-rank]")].map((li) => li.querySelector("span:not([data-icon])")?.textContent ?? "");
    const more = () => host!.querySelector<HTMLButtonElement>('[data-testid="pr-checks-more"]')!;

    expect(names().length).toBe(CHECK_ROWS_SHOWN);
    expect(names()[0]).toBe("lint");
    expect(more().textContent).toBe("Show 5 more passing");
    expect(more().getAttribute("aria-expanded")).toBe("false");

    await act(async () => more().click());
    expect(names()).toEqual(["lint", ...Array.from({ length: 12 }, (_, i) => `ok-${i}`)]);
    expect(names().some((n) => n.startsWith("skip-"))).toBe(false);
    expect(more().textContent).toBe("Show fewer");
    expect(more().getAttribute("aria-expanded")).toBe("true");

    await act(async () => more().click());
    expect(names().length).toBe(CHECK_ROWS_SHOWN);
    expect(more().textContent).toBe("Show 5 more passing");
  });

  test("an opened list stays open when the task refreshes with new check objects, and re-sorts as one fails", async () => {
    host = document.createElement("div");
    document.body.append(host);
    root = createRoot(host);
    const render = (list: ReturnType<typeof done>[]) => root!.render(<PullRequestPanel pr={{ number: 9, url: "#", title: "t", repositoryName: "r", state: "open", review: "pending", checks: list }} />);
    const checks = Array.from({ length: 12 }, (_, i) => done(`ok-${i}`, "success"));
    await act(async () => render(checks));
    const more = () => host!.querySelector<HTMLButtonElement>('[data-testid="pr-checks-more"]');
    await act(async () => more()!.click());
    // A poll: new objects, one check now failed.
    await act(async () => render(checks.map((c) => (c.name === "ok-7" ? { ...c, conclusion: "failure" } : { ...c }))));
    expect(more()!.textContent).toBe("Show fewer");
    expect(host.querySelector("li[data-rank]")?.textContent).toContain("ok-7");
    // CI starts again on a new push with three checks: every row shows, and no button is left to fold nothing.
    await act(async () => render(checks.slice(0, 3)));
    expect(host.querySelectorAll("li[data-rank]").length).toBe(3);
    expect(more()).toBeNull();
  });
});
