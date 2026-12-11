#!/usr/bin/env node
/**
 * Kroma Design System 8-Gate Automated Linter (`DESIGN.md` v1.1 Section 5)
 *
 * Gates:
 *  1. Disallow raw hex (`#...`) and `rgb(` in view CSS (all CSS except `src/design/tokens.css`)
 *  2. Disallow raw `rgba(`, `hsl(`, `hsla(`, `oklch(`, `oklab(` in view CSS (only `tokens.css` allowed)
 *  3. Enforce equal-channel neutral gray (`R === G === B`) on all `--kr-bg-*` and `--kr-text-*` 6-digit hex in `tokens.css`
 *  4. Disallow `transition: all` or transitions on layout properties (`width|height|top|left|right|bottom|margin|padding`)
 *  5. Disallow raw native `<select>` elements in TSX/HTML
 *  6. Disallow Emoji characters in UI source files (`src/**`)
 *  7. Disallow heavy box-shadows with blur radius > 20px
 *  8. Disallow raw `<div onClick` or `<span onClick` masquerading as buttons in business components
 */

import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const WEB_ROOT = path.resolve(__dirname, "..");
const SRC_ROOT = path.join(WEB_ROOT, "src");
const TOKENS_FILE = path.normalize(path.join(SRC_ROOT, "design", "tokens.css"));

/**
 * Recursively collect files with matching extensions.
 */
function walkFiles(dir, exts, out = []) {
  if (!fs.existsSync(dir)) return out;
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) {
      walkFiles(full, exts, out);
    } else if (exts.includes(path.extname(entry.name))) {
      out.push(full);
    }
  }
  return out;
}

/**
 * Strip CSS block comments while keeping line counts intact.
 */
function stripCssComments(text) {
  return text.replace(/\/\*[\s\S]*?\*\//g, (m) => m.replace(/[^\n]/g, " "));
}

/**
 * Exported runner so Vitest can also unit-test all 8 gates directly.
 */
export function runDesignChecks(rootDir = WEB_ROOT) {
  const srcDir = path.join(rootDir, "src");
  const tokensPath = path.normalize(path.join(srcDir, "design", "tokens.css"));
  const violations = [];

  const rel = (p) => path.relative(rootDir, p).replace(/\\/g, "/");

  const cssFiles = walkFiles(srcDir, [".css"]);
  const codeFiles = walkFiles(srcDir, [".ts", ".tsx", ".css"]);
  const tsxFiles = walkFiles(srcDir, [".tsx"]);

  // Gate 3: tokens.css neutral gray guard (R === G === B for --kr-bg-* and --kr-text-*)
  if (!fs.existsSync(tokensPath)) {
    violations.push({
      gate: 3,
      file: rel(tokensPath),
      line: 1,
      message: "Missing src/design/tokens.css",
    });
  } else {
    const rawTokens = stripCssComments(fs.readFileSync(tokensPath, "utf8"));
    const lines = rawTokens.split(/\r?\n/);
    const neutralTokenRe = /--(kr-(?:bg|text)-[a-z0-9-]+)\s*:\s*#([0-9a-fA-F]{6})\b/g;
    lines.forEach((line, idx) => {
      let m;
      while ((m = neutralTokenRe.exec(line)) !== null) {
        const [, tokenName, hex] = m;
        const r = hex.slice(0, 2).toLowerCase();
        const g = hex.slice(2, 4).toLowerCase();
        const b = hex.slice(4, 6).toLowerCase();
        if (r !== g || g !== b) {
          violations.push({
            gate: 3,
            file: rel(tokensPath),
            line: idx + 1,
            message: `--${tokenName}: #${hex} violates zero-chroma neutral gray rule (R=${r}, G=${g}, B=${b})`,
          });
        }
      }
    });
  }

  // CSS Gates (1, 2, 4, 7)
  const hexRe = /#(?:[0-9a-fA-F]{3,4}|[0-9a-fA-F]{6}|[0-9a-fA-F]{8})\b/g;
  const rgbRe = /\brgb\s*\(/gi;
  const colorFnRe = /\b(?:rgba|hsla?|oklch|oklab)\s*\(/gi;
  const transitionAllRe = /\btransition(?:-property)?\s*:[^;]*\ball\b/i;
  const layoutTransitionRe =
    /\btransition(?:-property)?\s*:[^;]*\b(?:width|height|top|left|right|bottom|margin(?:-[a-z]+)?|padding(?:-[a-z]+)?)\b/i;
  const boxShadowRe = /\bbox-shadow\s*:\s*([^;]+)/gi;

  for (const file of cssFiles) {
    const isTokens = path.normalize(file) === tokensPath;
    const content = stripCssComments(fs.readFileSync(file, "utf8"));
    const lines = content.split(/\r?\n/);

    lines.forEach((line, idx) => {
      const lineNo = idx + 1;

      if (!isTokens) {
        // Gate 1: raw hex and rgb(
        if (hexRe.test(line)) {
          violations.push({
            gate: 1,
            file: rel(file),
            line: lineNo,
            message: `Raw hex color found in view CSS: ${line.trim()}`,
          });
        }
        hexRe.lastIndex = 0;

        if (rgbRe.test(line)) {
          violations.push({
            gate: 1,
            file: rel(file),
            line: lineNo,
            message: `Raw rgb() found in view CSS: ${line.trim()}`,
          });
        }
        rgbRe.lastIndex = 0;

        // Gate 2: raw rgba/hsl/oklch/oklab
        if (colorFnRe.test(line)) {
          violations.push({
            gate: 2,
            file: rel(file),
            line: lineNo,
            message: `Raw color function (rgba/hsl/oklch) found in view CSS: ${line.trim()}`,
          });
        }
        colorFnRe.lastIndex = 0;
      }

      // Gate 4: transition: all or layout property transition
      if (transitionAllRe.test(line)) {
        violations.push({
          gate: 4,
          file: rel(file),
          line: lineNo,
          message: `Forbidden 'transition: all' found: ${line.trim()}`,
        });
      }
      if (layoutTransitionRe.test(line)) {
        violations.push({
          gate: 4,
          file: rel(file),
          line: lineNo,
          message: `Forbidden layout-property transition found: ${line.trim()}`,
        });
      }

      // Gate 7: heavy box-shadow (blur > 20px) in any CSS including tokens.css
      let sm;
      while ((sm = boxShadowRe.exec(line)) !== null) {
        const val = sm[1];
        const layers = val.split(",");
        for (const layer of layers) {
          const cleanLayer = layer.replace(/\b(?:rgba?|hsla?|oklch|oklab|var)\s*\([^)]*\)/gi, "");
          const lenMatches = [...cleanLayer.matchAll(/(?:^|\s)(-?\d+(?:\.\d+)?)(?:px)?(?=\s|$|,)/g)].map(
            (x) => Number.parseFloat(x[1]),
          );
          // box-shadow syntax: offset-x offset-y [blur-radius [spread-radius]]
          if (lenMatches.length >= 3 && lenMatches[2] > 20) {
            violations.push({
              gate: 7,
              file: rel(file),
              line: lineNo,
              message: `Heavy box-shadow blur (${lenMatches[2]}px > 20px): ${line.trim()}`,
            });
          }
        }
      }
      boxShadowRe.lastIndex = 0;
    });
  }

  // Gate 7 also check CSS custom properties containing shadow values in tokens.css
  if (fs.existsSync(tokensPath)) {
    const content = stripCssComments(fs.readFileSync(tokensPath, "utf8"));
    const lines = content.split(/\r?\n/);
    const shadowVarRe = /--kr-shadow-[a-z0-9-]+\s*:\s*([^;]+)/gi;
    lines.forEach((line, idx) => {
      let sm;
      while ((sm = shadowVarRe.exec(line)) !== null) {
        const layers = sm[1].split(",");
        for (const layer of layers) {
          const cleanLayer = layer.replace(/\b(?:rgba?|hsla?|oklch|oklab|var)\s*\([^)]*\)/gi, "");
          const lenMatches = [...cleanLayer.matchAll(/(?:^|\s)(-?\d+(?:\.\d+)?)(?:px)?(?=\s|$|,)/g)].map(
            (x) => Number.parseFloat(x[1]),
          );
          if (lenMatches.length >= 3 && lenMatches[2] > 20) {
            violations.push({
              gate: 7,
              file: rel(tokensPath),
              line: idx + 1,
              message: `Heavy shadow token blur (${lenMatches[2]}px > 20px): ${line.trim()}`,
            });
          }
        }
      }
      shadowVarRe.lastIndex = 0;
    });
  }

  // Gate 5 (native <select>) and Gate 8 (<div onClick> / <span onClick>, single-line or multi-line)
  const selectTagRe = /<select\b/gi;
  const clickableDivSpanRe = /<(?:div|span)\b[^>]*\bonClick\s*=/g;

  const lineOfOffset = (text, offset) => text.slice(0, offset).split(/\r?\n/).length;

  const htmlFile = path.join(rootDir, "index.html");
  const markupFiles = fs.existsSync(htmlFile) ? [...tsxFiles, htmlFile] : [...tsxFiles];

  for (const file of markupFiles) {
    const content = fs.readFileSync(file, "utf8");
    let m;
    while ((m = selectTagRe.exec(content)) !== null) {
      violations.push({
        gate: 5,
        file: rel(file),
        line: lineOfOffset(content, m.index),
        message: `Forbidden raw native <select> found`,
      });
    }
    selectTagRe.lastIndex = 0;

    while ((m = clickableDivSpanRe.exec(content)) !== null) {
      violations.push({
        gate: 8,
        file: rel(file),
        line: lineOfOffset(content, m.index),
        message: `Forbidden clickable <div>/<span> found (use semantic <button>)`,
      });
    }
    clickableDivSpanRe.lastIndex = 0;
  }

  // Gate 6: Emoji check across all UI source files
  const emojiRe = /\p{Extended_Pictographic}/u;
  for (const file of codeFiles) {
    const content = fs.readFileSync(file, "utf8");
    const lines = content.split(/\r?\n/);
    lines.forEach((line, idx) => {
      const m = emojiRe.exec(line);
      if (m) {
        violations.push({
          gate: 6,
          file: rel(file),
          line: idx + 1,
          message: `Forbidden Emoji character '${m[0]}' found: ${line.trim()}`,
        });
      }
    });
  }

  return {
    checkedCssFiles: cssFiles.length,
    checkedTsxFiles: tsxFiles.length,
    checkedTotalFiles: codeFiles.length,
    violations,
  };
}

// Run as CLI if executed directly
const isMain =
  process.argv[1] && path.resolve(process.argv[1]) === path.resolve(fileURLToPath(import.meta.url));

if (isMain) {
  const report = runDesignChecks(WEB_ROOT);
  if (report.violations.length > 0) {
    console.error(
      `[check:design] FAILED with ${report.violations.length} violation(s) across ${report.checkedTotalFiles} file(s):`,
    );
    for (const v of report.violations) {
      console.error(`  [Gate ${v.gate}] ${v.file}:${v.line} — ${v.message}`);
    }
    process.exit(1);
  } else {
    console.log(
      `[check:design] PASS — 8/8 gates passed (0 violations across ${report.checkedTotalFiles} files: ${report.checkedCssFiles} CSS, ${report.checkedTsxFiles} TSX).`,
    );
  }
}
