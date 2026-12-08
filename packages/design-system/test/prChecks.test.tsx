/**
 * The pull request panel's list of checks, mounted: eight rows, the rest
 * opened in place behind "Show N more" and folded back with "Show fewer".
 */

import { afterEach, describe, expect, test } from "bun:test";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import type { PrCheck } from "@dude/domain";
import { CHECK_ROWS_SHOWN, PullRequestPanel } from "../src/components/PullRequestPanel.tsx";

let root: Root | null = null;
let host: HTMLElement | null = null;
afterEach(async () => {
  await act(async () => root?.unmount());
  host?.remove();
  root = host = null;
});

const done = (name: string, conclusion: string): PrCheck => ({ name, status: "completed", conclusion });
const passed = (n: number) => Array.from({ length: n }, (_, i) => done(`ok-${i}`, "success"));
const render = (checks: PrCheck[]) => {
  if (!root) {
    host = document.createElement("div");
    document.body.append(host);
    root = createRoot(host);
  }
  return act(async () => root!.render(<PullRequestPanel pr={{ number: 9, url: "#", title: "t", repositoryName: "r", state: "open", review: "pending", checks }} />));
};
const names = () => [...host!.querySelectorAll("li[data-rank]")].map((li) => li.querySelector("span:not([data-icon])")?.textContent ?? "");
const more = () => host!.querySelector<HTMLButtonElement>('[data-testid="pr-checks-more"]');
const click = () => act(async () => more()!.click());

describe("PullRequestPanel checks, mounted", () => {
  test("Show N more opens every check that ran in place, still worst first; Show fewer folds it back", async () => {
    await render([...Array.from({ length: 4 }, (_, i) => done(`skip-${i}`, "skipped")), ...passed(12), done("lint", "failure")]);

    expect(names().length).toBe(CHECK_ROWS_SHOWN);
    expect(names()[0]).toBe("lint");
    expect(more()!.textContent).toBe("Show 5 more passing");
    expect(more()!.getAttribute("aria-expanded")).toBe("false");

    await click();
    expect(names()).toEqual(["lint", ...passed(12).map((c) => c.name)]);
    expect(names().some((n) => n.startsWith("skip-"))).toBe(false);
    expect(more()!.textContent).toBe("Show fewer");
    expect(more()!.getAttribute("aria-expanded")).toBe("true");

    await click();
    expect(names().length).toBe(CHECK_ROWS_SHOWN);
    expect(more()!.textContent).toBe("Show 5 more passing");
  });

  test("an opened list stays open when the task refreshes with new check objects, and re-sorts as one fails", async () => {
    const checks = passed(12);
    await render(checks);
    await click();
    // A poll: new objects, one check now failed.
    await render(checks.map((c) => (c.name === "ok-7" ? { ...c, conclusion: "failure" } : { ...c })));
    expect(more()!.textContent).toBe("Show fewer");
    expect(host!.querySelector("li[data-rank]")?.textContent).toContain("ok-7");
    // CI starts again on a new push with three checks: every row shows, and no button is left to fold nothing.
    await render(checks.slice(0, 3));
    expect(host!.querySelectorAll("li[data-rank]").length).toBe(3);
    expect(more()).toBeNull();
    // Grown back past eight, it comes back folded.
    await render(checks);
    expect(more()!.textContent).toBe("Show 4 more passing");
  });
});
