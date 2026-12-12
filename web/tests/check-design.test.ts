import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { describe, expect, it } from "vitest";
// @ts-expect-error ESM script module without .d.ts
import { runDesignChecks } from "../scripts/check-design.mjs";

function withTempFixture(
  files: Record<string, string>,
  fn: (root: string) => void,
): void {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "kroma-design-gate-"));
  try {
    for (const [rel, content] of Object.entries(files)) {
      const full = path.join(dir, rel);
      fs.mkdirSync(path.dirname(full), { recursive: true });
      fs.writeFileSync(full, content, "utf8");
    }
    fn(dir);
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
}

describe("Kroma 8-Gate Design System Linter (`check-design.mjs`)", () => {
  it("passes all 8 gates with 0 violations on the real web/ workspace", () => {
    const webRoot = path.resolve(__dirname, "..");
    const report = runDesignChecks(webRoot);
    expect(report.violations).toEqual([]);
    expect(report.checkedCssFiles).toBeGreaterThanOrEqual(2);
    expect(report.checkedTsxFiles).toBeGreaterThanOrEqual(10);
  });

  it("catches all 8 forbidden pattern classes on synthetic fixtures", () => {
    const baseTokens = `:root { --kr-bg-stage: #0d0d0d; --kr-text-primary: #f2f2f2; }\n`;

    // Gate 1: raw hex & rgb() in view CSS
    withTempFixture(
      {
        "src/design/tokens.css": baseTokens,
        "src/styles/view.css": `.a { color: #ffffff; background: rgb(10, 10, 10); }\n`,
      },
      (dir) => {
        const res = runDesignChecks(dir);
        expect(res.violations.filter((v: { gate: number }) => v.gate === 1).length).toBe(2);
      },
    );

    // Gate 2: raw rgba/hsl/oklch/color-mix in view CSS
    withTempFixture(
      {
        "src/design/tokens.css": baseTokens,
        "src/styles/view.css": `.a { color: rgba(255,255,255,0.5); border-color: oklch(0.5 0.1 200); background: color-mix(in srgb, white 10%, black); }\n`,
      },
      (dir) => {
        const res = runDesignChecks(dir);
        expect(res.violations.filter((v: { gate: number }) => v.gate === 2).length).toBe(3);
      },
    );

    // Gate 3: non-neutral gray, space-separated rgb, 8-digit hex, and accent var bypass on --kr-bg-* / --kr-text-*
    withTempFixture(
      {
        "src/design/tokens.css": `:root {\n  --kr-bg-panel: rgb(10 20 30);\n  --kr-bg-hover: #123456ff;\n  --kr-text-primary: var(--kr-accent);\n  --kr-bg-bad: #161820;\n}\n`,
      },
      (dir) => {
        const res = runDesignChecks(dir);
        expect(res.violations.filter((v: { gate: number }) => v.gate === 3).length).toBe(4);
      },
    );

    // Gate 4: transition: all, implicit-all (missing property), and multiline layout property transition
    withTempFixture(
      {
        "src/design/tokens.css": baseTokens,
        "src/styles/view.css": `.a { transition: all 150ms ease; }\n.b { transition: 180ms ease; }\n.c {\n  transition:\n    opacity 120ms ease,\n    width 180ms ease;\n}\n`,
      },
      (dir) => {
        const res = runDesignChecks(dir);
        expect(res.violations.filter((v: { gate: number }) => v.gate === 4).length).toBe(3);
      },
    );

    // Gate 5: raw native <select>
    withTempFixture(
      {
        "src/design/tokens.css": baseTokens,
        "src/components/Bad.tsx": `export const Bad = () => <select><option>A</option></select>;\n`,
      },
      (dir) => {
        const res = runDesignChecks(dir);
        expect(res.violations.filter((v: { gate: number }) => v.gate === 5).length).toBe(1);
      },
    );

    // Gate 6: Emoji in UI source & index.html (pictograph, regional flag, keycap)
    withTempFixture(
      {
        "src/design/tokens.css": baseTokens,
        "src/components/Bad.tsx": `export const Bad = () => <button>\u{1F525} Apply</button>;\n`,
        "index.html": `<!doctype html><html><head><title>Kroma 1\uFE0F\u20E3</title></head></html>\n`,
      },
      (dir) => {
        const res = runDesignChecks(dir);
        expect(res.violations.filter((v: { gate: number }) => v.gate === 6).length).toBe(2);
      },
    );

    // Gate 7: heavy box-shadow (blur > 20px), including multi-line shadow lists & unapproved shadow var()
    withTempFixture(
      {
        "src/design/tokens.css": `:root { --kr-bg-stage: #0d0d0d; --kr-shadow-huge: 0 12px 36px rgba(0,0,0,0.5); }\n`,
        "src/styles/view.css": `.card {\n  box-shadow:\n    0 2px 6px var(--kr-backdrop),\n    0 8px 28px var(--kr-backdrop);\n}\n.sneaky { box-shadow: var(--kr-unknown-shadow); }\n`,
      },
      (dir) => {
        const res = runDesignChecks(dir);
        expect(res.violations.filter((v: { gate: number }) => v.gate === 7).length).toBe(3);
      },
    );

    // Gate 8: clickable <div onClick> / <span on:click>, including arrow callbacks before onClick
    withTempFixture(
      {
        "src/design/tokens.css": baseTokens,
        "src/components/Bad.tsx": `export const Bad = () => <div class="x" onMouseEnter={() => { if (1 > 0) {} }} onClick={() => {}}><span on:click={() => {}}>hi</span></div>;\n`,
      },
      (dir) => {
        const res = runDesignChecks(dir);
        expect(res.violations.filter((v: { gate: number }) => v.gate === 8).length).toBe(2);
      },
    );
  });

  it("allows valid CSS ID selectors, TSX comments/strings mentioning <select>, neutral token aliases, and accessible interactive roles", () => {
    withTempFixture(
      {
        "src/design/tokens.css": `:root {\n  --kr-bg-stage: #0d0d0d;\n  --kr-bg-alias: var(--kr-bg-stage);\n  --kr-text-primary: #f2f2f2;\n  --kr-shadow-ok: 0 4px 16px rgba(0, 0, 0, 0.4);\n}\n`,
        "src/styles/view.css": `#app {\n  background-color: var(--kr-bg-stage);\n  color: var(--kr-text-primary);\n  box-shadow: var(--kr-shadow-ok);\n  transition:\n    opacity 120ms ease,\n    transform 180ms cubic-bezier(0.2, 0, 0, 1);\n}\n`,
        "src/components/Good.tsx": `// Never use <select> in darkroom UI!\nexport const Good = () => {\n  const note = "<select> is forbidden";\n  return <div role="button" tabIndex={0} onClick={() => {}}>{note}</div>;\n};\n`,
        "index.html": `<!doctype html><html><head><title>Kroma</title></head><body><!-- <select></select> --><div id="app"></div></body></html>\n`,
      },
      (dir) => {
        const res = runDesignChecks(dir);
        expect(res.violations).toEqual([]);
      },
    );
  });
});
