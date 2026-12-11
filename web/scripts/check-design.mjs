#!/usr/bin/env node
/**
 * Kroma Design System 8-Gate Automated Linter (`DESIGN.md` v1.1 Section 5 · Hardened R2)
 *
 * Gates:
 *  1. Disallow raw hex (`#...`) and `rgb(` in view CSS (all CSS except `src/design/tokens.css`)
 *  2. Disallow raw `rgba(`, `hsl(`, `hsla(`, `oklch(`, `oklab(` in view CSS (only `tokens.css` allowed)
 *  3. Enforce equal-channel neutral gray (`R === G === B`) on ALL `--kr-bg-*` and `--kr-text-*`
 *     hex (#RGB / #RRGGBB) or rgb()/rgba() values in `tokens.css`
 *  4. Disallow `transition: all` or transitions on layout properties (`width|height|top|left|right|bottom|margin|padding`)
 *  5. Disallow raw native `<select>` elements in TSX/HTML
 *  6. Disallow Emoji characters in UI source files (`src/**`)
 *  7. Disallow heavy box-shadows with blur radius > 20px (including multi-line rules and `--kr-shadow-*` tokens)
 *  8. Disallow raw `<div onClick>` or `<span onClick>` masquerading as buttons (correctly tracks `{...}` JSX braces so `=>` arrows never hide `onClick=`)
 */

import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const WEB_ROOT = path.resolve(__dirname, "..");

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

function stripCssComments(text) {
  return text.replace(/\/\*[\s\S]*?\*\//g, (m) => m.replace(/[^\n]/g, " "));
}

function lineOfOffset(text, offset) {
  return text.slice(0, offset).split(/\r?\n/).length;
}

/**
 * Extract opening JSX tags (`<div ...>` / `<span ...>`) safely ignoring `>` inside `{...}` expressions
 * (such as `onMouseEnter={() => ...}`) and quoted strings.
 */
function findOpeningTags(content, tagNames) {
  const results = [];
  const tagStartRe = new RegExp(`<(${tagNames.join("|")})(?=[\\s/>])`, "g");
  let match;
  while ((match = tagStartRe.exec(content)) !== null) {
    const startIdx = match.index;
    let i = startIdx + match[0].length;
    let braceDepth = 0;
    let quote = null;
    while (i < content.length) {
      const ch = content[i];
      if (quote) {
        if (ch === "\\" && i + 1 < content.length) {
          i += 2;
          continue;
        }
        if (ch === quote) quote = null;
      } else {
        if (ch === '"' || ch === "'" || ch === "`") {
          quote = ch;
        } else if (ch === "{") {
          braceDepth++;
        } else if (ch === "}") {
          braceDepth = Math.max(0, braceDepth - 1);
        } else if (ch === ">" && braceDepth === 0) {
          results.push({
            tag: match[1],
            start: startIdx,
            snippet: content.slice(startIdx, i + 1),
          });
          break;
        }
      }
      i++;
    }
  }
  return results;
}

function checkHeavyShadowDeclaration(valStr) {
  const layers = valStr.split(",");
  const badBlurs = [];
  for (const layer of layers) {
    const cleanLayer = layer.replace(/\b(?:rgba?|hsla?|oklch|oklab|var)\s*\([^)]*\)/gi, "");
    const lenMatches = [
      ...cleanLayer.matchAll(/(?:^|\s)(-?\d+(?:\.\d+)?)(?:px)?(?=\s|$|,)/g),
    ].map((x) => Number.parseFloat(x[1]));
    if (lenMatches.length >= 3 && lenMatches[2] > 20) {
      badBlurs.push(lenMatches[2]);
    }
  }
  return badBlurs;
}

export function runDesignChecks(rootDir = WEB_ROOT) {
  const srcDir = path.join(rootDir, "src");
  const tokensPath = path.normalize(path.join(srcDir, "design", "tokens.css"));
  const violations = [];
  const rel = (p) => path.relative(rootDir, p).replace(/\\/g, "/");

  const cssFiles = walkFiles(srcDir, [".css"]);
  const codeFiles = walkFiles(srcDir, [".ts", ".tsx", ".css"]);
  const tsxFiles = walkFiles(srcDir, [".tsx"]);

  // Gate 3: tokens.css strict neutral gray guard (R === G === B for ALL --kr-bg-* and --kr-text-*)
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
    const neutralDeclRe = /--(kr-(?:bg|text)-[a-z0-9-]+)\s*:\s*([^;]+)/gi;
    lines.forEach((line, idx) => {
      let m;
      while ((m = neutralDeclRe.exec(line)) !== null) {
        const [, tokenName, val] = m;
        const hex6 = val.match(/#([0-9a-fA-F]{6})\b/);
        if (hex6) {
          const h = hex6[1].toLowerCase();
          const r = h.slice(0, 2);
          const g = h.slice(2, 4);
          const b = h.slice(4, 6);
          if (r !== g || g !== b) {
            violations.push({
              gate: 3,
              file: rel(tokensPath),
              line: idx + 1,
              message: `--${tokenName}: #${hex6[1]} violates zero-chroma neutral gray rule (R=${r}, G=${g}, B=${b})`,
            });
          }
          continue;
        }
        const hex3 = val.match(/#([0-9a-fA-F]{3})\b/);
        if (hex3) {
          const [r, g, b] = hex3[1].toLowerCase().split("");
          if (r !== g || g !== b) {
            violations.push({
              gate: 3,
              file: rel(tokensPath),
              line: idx + 1,
              message: `--${tokenName}: #${hex3[1]} violates zero-chroma neutral gray rule`,
            });
          }
          continue;
        }
        const rgb = val.match(/rgba?\(\s*(\d+)\s*,\s*(\d+)\s*,\s*(\d+)/i);
        if (rgb && (rgb[1] !== rgb[2] || rgb[2] !== rgb[3])) {
          violations.push({
            gate: 3,
            file: rel(tokensPath),
            line: idx + 1,
            message: `--${tokenName}: ${rgb[0]} violates zero-chroma neutral gray rule`,
          });
        }
      }
      neutralDeclRe.lastIndex = 0;
    });
  }

  // CSS Gates (1, 2, 4, 7)
  const hexRe = /#(?:[0-9a-fA-F]{3,4}|[0-9a-fA-F]{6}|[0-9a-fA-F]{8})\b/g;
  const rgbRe = /\brgb\s*\(/gi;
  const colorFnRe = /\b(?:rgba|hsla?|oklch|oklab)\s*\(/gi;
  const transitionAllRe = /\btransition(?:-property)?\s*:[^;]*\ball\b/i;
  const layoutTransitionRe =
    /\btransition(?:-property)?\s*:[^;]*\b(?:width|height|top|left|right|bottom|margin(?:-[a-z]+)?|padding(?:-[a-z]+)?)\b/i;

  for (const file of cssFiles) {
    const isTokens = path.normalize(file) === tokensPath;
    const content = stripCssComments(fs.readFileSync(file, "utf8"));
    const lines = content.split(/\r?\n/);

    lines.forEach((line, idx) => {
      const lineNo = idx + 1;

      if (!isTokens) {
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
    });

    // Gate 7 across full file content (catches single-line AND multi-line box-shadow / --kr-shadow-*)
    const shadowDeclRe = /(?:box-shadow|--kr-shadow-[a-z0-9-]+)\s*:\s*([^;{}]+)/gi;
    let sm;
    while ((sm = shadowDeclRe.exec(content)) !== null) {
      for (const blur of checkHeavyShadowDeclaration(sm[1])) {
        violations.push({
          gate: 7,
          file: rel(file),
          line: lineOfOffset(content, sm.index),
          message: `Heavy box-shadow blur (${blur}px > 20px)`,
        });
      }
    }
  }

  // Gate 5 (native <select>) and Gate 8 (brace-aware <div onClick> / <span onClick>)
  const selectTagRe = /<select\b/gi;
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

    for (const tag of findOpeningTags(content, ["div", "span"])) {
      if (/\bonClick\s*=/.test(tag.snippet)) {
        violations.push({
          gate: 8,
          file: rel(file),
          line: lineOfOffset(content, tag.start),
          message: `Forbidden clickable <${tag.tag} onClick> found (use semantic <button>)`,
        });
      }
    }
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
