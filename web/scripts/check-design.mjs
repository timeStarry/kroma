#!/usr/bin/env node
/**
 * Kroma Design System 8-Gate Automated Linter (`DESIGN.md` v1.1 Section 5 · R5 Structured CSS & TS AST)
 *
 * Uses a structured CSS tokenizer/declaration parser (zero raw-regex false positives on `#id` selectors,
 * catches multi-line transitions/shadows & implicit `transition: 180ms` = `all`) and TypeScript's real
 * TSX AST parser (`ts.createSourceFile`) for `<select>` and clickable non-semantic `<div>`/`<span>` checks.
 *
 * Gates:
 *  1. Disallow raw hex (`#...`) and `rgb(` in view CSS declaration values (all CSS except `src/design/tokens.css`)
 *  2. Disallow raw `rgba(`, `hsl(`, `hsla(`, `oklch(`, `oklab(`, `color-mix(` in view CSS declaration values
 *  3. Enforce equal-channel 6-digit hex `#RRGGBB` (`R === G === B`) or neutral `var(--kr-bg-… / --kr-text-…)` alias
 *     on ALL `--kr-bg-*` and `--kr-text-*` declarations in ANY CSS file
 *  4. Disallow `transition: all`, implicit-all (`transition: 180ms`), and layout-property transitions (multi-line safe)
 *  5. Disallow raw native `<select>` JSX/HTML elements (AST-verified, ignores comments & string literals)
 *  6. Disallow Emoji pictographs, regional flags, and keycap sequences in `src/**` and `index.html`
 *  7. Disallow heavy box-shadows with blur radius > 20px or unapproved `var(--...)` shadow/blur tokens
 *  8. Disallow clickable `<div>`/`<span>` (`onClick` / `onclick` / `on:click`) lacking interactive ARIA role + tabIndex
 */

import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import ts from "typescript";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const WEB_ROOT = path.resolve(__dirname, "..");

const FORBIDDEN_TRANSITION_PROPS = new Set([
  "all",
  "width",
  "height",
  "min-width",
  "max-width",
  "min-height",
  "max-height",
  "top",
  "left",
  "right",
  "bottom",
  "inset",
  "inset-inline",
  "inset-block",
  "margin",
  "margin-top",
  "margin-right",
  "margin-bottom",
  "margin-left",
  "margin-inline",
  "margin-block",
  "padding",
  "padding-top",
  "padding-right",
  "padding-bottom",
  "padding-left",
  "padding-inline",
  "padding-block",
  "grid-template-columns",
  "grid-template-rows",
  "flex",
  "flex-basis",
  "flex-grow",
  "flex-shrink",
  "gap",
  "row-gap",
  "column-gap",
  "border-width",
  "font-size",
  "line-height",
]);

const TRANSITION_NON_PROP_KEYWORDS = new Set([
  "ease",
  "ease-in",
  "ease-out",
  "ease-in-out",
  "linear",
  "step-start",
  "step-end",
  "normal",
  "allow-discrete",
]);

const GLOBAL_CSS_KEYWORDS = new Set(["none", "inherit", "initial", "unset", "revert"]);

const ALLOWED_INTERACTIVE_ROLES = new Set([
  "button",
  "slider",
  "separator",
  "option",
  "tab",
  "menuitem",
  "switch",
  "checkbox",
  "radio",
  "combobox",
  "listbox",
  "textbox",
  "application",
]);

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

function stripHtmlComments(text) {
  return text.replace(/<!--[\s\S]*?-->/g, (m) => m.replace(/[^\n]/g, " "));
}

function lineOfOffset(text, offset) {
  let line = 1;
  for (let i = 0; i < offset && i < text.length; i++) {
    if (text.charCodeAt(i) === 10) line++;
  }
  return line;
}

/**
 * Structured CSS declaration parser.
 * Strips comments preserving line offsets, skips selector/at-rule preludes at `{`,
 * and emits complete single-line or multi-line `{ prop, value, line }` declarations.
 */
function parseCssDeclarations(rawText) {
  const text = stripCssComments(rawText);
  const decls = [];
  let stmtStart = 0;
  let quote = null;
  let parenDepth = 0;

  const flushStatement = (endIdx) => {
    const rawStmt = text.slice(stmtStart, endIdx);
    // Find top-level colon outside strings and parens
    let colonIdx = -1;
    let q = null;
    let pd = 0;
    for (let j = 0; j < rawStmt.length; j++) {
      const ch = rawStmt[j];
      if (q) {
        if (ch === "\\" && j + 1 < rawStmt.length) {
          j++;
          continue;
        }
        if (ch === q) q = null;
      } else if (ch === '"' || ch === "'") {
        q = ch;
      } else if (ch === "(") {
        pd++;
      } else if (ch === ")") {
        pd = Math.max(0, pd - 1);
      } else if (ch === ":" && pd === 0) {
        colonIdx = j;
        break;
      }
    }
    if (colonIdx === -1) return;

    const rawPropPart = rawStmt.slice(0, colonIdx);
    const prop = rawPropPart.trim();
    if (!prop || !/^(?:--[a-zA-Z0-9_-]+|[a-zA-Z-]+)$/.test(prop)) return;

    const value = rawStmt.slice(colonIdx + 1).trim();
    const leadWs = rawPropPart.length - rawPropPart.trimStart().length;
    decls.push({
      prop: prop.toLowerCase(),
      rawProp: prop,
      value,
      line: lineOfOffset(text, stmtStart + leadWs),
    });
  };

  for (let i = 0; i < text.length; i++) {
    const ch = text[i];
    if (quote) {
      if (ch === "\\" && i + 1 < text.length) {
        i++;
        continue;
      }
      if (ch === quote) quote = null;
      continue;
    }
    if (ch === '"' || ch === "'") {
      quote = ch;
    } else if (ch === "(") {
      parenDepth++;
    } else if (ch === ")") {
      parenDepth = Math.max(0, parenDepth - 1);
    } else if (parenDepth === 0) {
      if (ch === "{") {
        // Prelude before `{` is a selector or @-rule header — never a declaration!
        stmtStart = i + 1;
      } else if (ch === ";" || ch === "}") {
        flushStatement(i);
        stmtStart = i + 1;
      }
    }
  }

  return decls;
}

function splitTopLevelCommas(str) {
  const parts = [];
  let start = 0;
  let quote = null;
  let pd = 0;
  for (let i = 0; i < str.length; i++) {
    const ch = str[i];
    if (quote) {
      if (ch === "\\" && i + 1 < str.length) {
        i++;
        continue;
      }
      if (ch === quote) quote = null;
    } else if (ch === '"' || ch === "'") {
      quote = ch;
    } else if (ch === "(") {
      pd++;
    } else if (ch === ")") {
      pd = Math.max(0, pd - 1);
    } else if (ch === "," && pd === 0) {
      parts.push(str.slice(start, i).trim());
      start = i + 1;
    }
  }
  const tail = str.slice(start).trim();
  if (tail) parts.push(tail);
  return parts;
}

function splitTopLevelWhitespace(str) {
  const tokens = [];
  let cur = "";
  let quote = null;
  let pd = 0;
  for (let i = 0; i < str.length; i++) {
    const ch = str[i];
    if (quote) {
      cur += ch;
      if (ch === "\\" && i + 1 < str.length) {
        cur += str[++i];
        continue;
      }
      if (ch === quote) quote = null;
    } else if (ch === '"' || ch === "'") {
      quote = ch;
      cur += ch;
    } else if (ch === "(") {
      pd++;
      cur += ch;
    } else if (ch === ")") {
      pd = Math.max(0, pd - 1);
      cur += ch;
    } else if (/\s/.test(ch) && pd === 0) {
      if (cur) {
        tokens.push(cur);
        cur = "";
      }
    } else {
      cur += ch;
    }
  }
  if (cur) tokens.push(cur);
  return tokens;
}

function stripImportant(val) {
  return val.replace(/\s*!important\s*$/i, "").trim();
}

function checkNeutralTokenValue(tokenName, rawVal) {
  const val = stripImportant(rawVal);
  // Strict Option 1: exact 6-digit equal-channel hex `#RRGGBB` (R === G === B)
  const hex6 = val.match(/^#([0-9a-fA-F]{6})$/);
  if (hex6) {
    const h = hex6[1].toLowerCase();
    const r = h.slice(0, 2);
    const g = h.slice(2, 4);
    const b = h.slice(4, 6);
    if (r === g && g === b) return null;
    return `${tokenName}: #${hex6[1]} violates zero-chroma neutral gray rule (R=${r}, G=${g}, B=${b})`;
  }
  // Strict Option 2: alias strictly referencing another `--kr-bg-*` or `--kr-text-*` neutral token
  if (/^var\(\s*--kr-(?:bg|text)-[a-z0-9-]+\s*\)$/i.test(val)) {
    return null;
  }
  return `${tokenName}: '${val}' must be an equal-channel 6-digit hex #RRGGBB (R===G===B) or var(--kr-bg-*/--kr-text-*) alias`;
}

function checkTransitionDeclaration(prop, rawVal) {
  const val = stripImportant(rawVal);
  if (GLOBAL_CSS_KEYWORDS.has(val.toLowerCase())) return [];
  const items = splitTopLevelCommas(val);
  const errors = [];

  if (prop === "transition-property") {
    for (const item of items) {
      const p = item.toLowerCase();
      if (GLOBAL_CSS_KEYWORDS.has(p)) continue;
      if (FORBIDDEN_TRANSITION_PROPS.has(p)) {
        errors.push(`Forbidden transition-property '${p}'`);
      }
    }
    return errors;
  }

  // `transition` shorthand
  for (const item of items) {
    const lowerItem = item.toLowerCase();
    if (!lowerItem || GLOBAL_CSS_KEYWORDS.has(lowerItem)) continue;

    const tokens = splitTopLevelWhitespace(item);
    let foundProp = null;
    for (const tok of tokens) {
      const low = tok.toLowerCase();
      if (/^[+-]?(?:\d+(?:\.\d+)?|\.\d+)(?:m?s)$/i.test(low)) continue;
      if (TRANSITION_NON_PROP_KEYWORDS.has(low)) continue;
      if (/^(?:cubic-bezier|steps|linear|var)\s*\(/i.test(low)) continue;
      foundProp = low;
      break;
    }

    if (!foundProp) {
      errors.push(`Implicit 'transition: all' (missing explicit property name in '${item}')`);
    } else if (FORBIDDEN_TRANSITION_PROPS.has(foundProp)) {
      errors.push(`Forbidden transition on '${foundProp}'`);
    }
  }
  return errors;
}

function checkShadowDeclaration(rawVal) {
  const val = stripImportant(rawVal);
  if (GLOBAL_CSS_KEYWORDS.has(val.toLowerCase())) return [];
  const layers = splitTopLevelCommas(val);
  const errors = [];

  for (const layer of layers) {
    const lowLayer = layer.toLowerCase();
    if (!lowLayer || GLOBAL_CSS_KEYWORDS.has(lowLayer)) continue;

    // Single var(--...) reference as entire box-shadow layer
    if (/^var\s*\([^)]+\)$/i.test(layer)) {
      if (!/^var\(\s*--kr-(?:focus-ring|shadow-[a-z0-9-]+)\s*\)$/i.test(layer)) {
        errors.push(`Unapproved shadow token '${layer}' (only --kr-focus-ring / --kr-shadow-* allowed)`);
      }
      continue;
    }

    const tokens = splitTopLevelWhitespace(layer);
    const lengthTokens = [];
    for (const tok of tokens) {
      const low = tok.toLowerCase();
      if (low === "inset") continue;
      if (/^#[0-9a-f]{3,8}$/i.test(low)) continue;
      if (/^(?:rgba?|hsla?|oklch|oklab|color-mix)\s*\(/i.test(low)) continue;
      if (/^(?:transparent|currentcolor|black|white)$/i.test(low)) continue;
      if (
        /^var\(\s*--kr-(?:bg|text|accent|border|status|backdrop|clip|mask|stage|crop|slider|scrollbar|hist|curve|hsl)[a-z0-9-]*\s*\)$/i.test(
          low,
        )
      ) {
        continue;
      }
      lengthTokens.push(tok);
    }

    for (const lt of lengthTokens) {
      if (/^var\s*\(/i.test(lt)) {
        errors.push(`Unresolved var() length/blur token '${lt}' in box-shadow`);
      }
    }

    if (lengthTokens.length >= 3) {
      const blurMatch = lengthTokens[2].match(/^(-?\d+(?:\.\d+)?)(px|rem|em)?$/i);
      if (blurMatch) {
        const num = Number.parseFloat(blurMatch[1]);
        const unit = (blurMatch[2] || "px").toLowerCase();
        const blurPx = unit === "rem" || unit === "em" ? num * 16 : num;
        if (blurPx > 20) {
          errors.push(`Heavy box-shadow blur (${blurPx}px > 20px)`);
        }
      }
    }
  }

  return errors;
}

function getJsxAttrName(attr, sf) {
  if (ts.isJsxAttribute(attr)) {
    return attr.name.getText(sf);
  }
  return null;
}

function getJsxAttrStringValue(attr) {
  if (!ts.isJsxAttribute(attr) || !attr.initializer) return null;
  if (ts.isStringLiteral(attr.initializer)) return attr.initializer.text;
  if (
    ts.isJsxExpression(attr.initializer) &&
    attr.initializer.expression &&
    ts.isStringLiteral(attr.initializer.expression)
  ) {
    return attr.initializer.expression.text;
  }
  return null;
}

function checkTsxAst(file, content, relFile, violations) {
  const sf = ts.createSourceFile(file, content, ts.ScriptTarget.Latest, true, ts.ScriptKind.TSX);

  const visit = (node) => {
    if (ts.isJsxOpeningElement(node) || ts.isJsxSelfClosingElement(node)) {
      const tagName = node.tagName.getText(sf);
      const line = sf.getLineAndCharacterOfPosition(node.getStart(sf)).line + 1;

      if (tagName === "select") {
        violations.push({
          gate: 5,
          file: relFile,
          line,
          message: "Forbidden raw native <select> JSX element found",
        });
      }

      if (tagName === "div" || tagName === "span") {
        let hasClickHandler = false;
        let hasInteractiveRole = false;
        let hasTabIndex = false;

        for (const prop of node.attributes.properties) {
          if (!ts.isJsxAttribute(prop)) continue;
          const name = getJsxAttrName(prop, sf);
          if (!name) continue;
          const lower = name.toLowerCase();

          if (lower === "onclick" || lower === "on:click") {
            hasClickHandler = true;
          } else if (lower === "role") {
            const roleVal = getJsxAttrStringValue(prop)?.toLowerCase() ?? "";
            if (ALLOWED_INTERACTIVE_ROLES.has(roleVal)) {
              hasInteractiveRole = true;
            }
          } else if (lower === "tabindex") {
            hasTabIndex = true;
          }
        }

        if (hasClickHandler && !(hasInteractiveRole && hasTabIndex)) {
          violations.push({
            gate: 8,
            file: relFile,
            line,
            message: `Forbidden clickable <${tagName} onClick> without semantic interactive role + tabIndex (use <button>)`,
          });
        }
      }
    }
    ts.forEachChild(node, visit);
  };

  visit(sf);
}

export function runDesignChecks(rootDir = WEB_ROOT) {
  const srcDir = path.join(rootDir, "src");
  const tokensPath = path.normalize(path.join(srcDir, "design", "tokens.css"));
  const htmlFile = path.join(rootDir, "index.html");
  const violations = [];
  const rel = (p) => path.relative(rootDir, p).replace(/\\/g, "/");

  const cssFiles = walkFiles(srcDir, [".css"]);
  const tsxFiles = walkFiles(srcDir, [".tsx"]);
  const codeFiles = walkFiles(srcDir, [".ts", ".tsx", ".css"]);
  if (fs.existsSync(htmlFile)) codeFiles.push(htmlFile);

  if (!fs.existsSync(tokensPath)) {
    violations.push({
      gate: 3,
      file: rel(tokensPath),
      line: 1,
      message: "Missing src/design/tokens.css",
    });
  }

  // ---- Structured CSS Gates (1, 2, 3, 4, 7) ----
  const hexColorRe = /#(?:[0-9a-fA-F]{3,4}|[0-9a-fA-F]{6}|[0-9a-fA-F]{8})\b/;
  const rgbFnRe = /\brgb\s*\(/i;
  const colorFnRe = /\b(?:rgba|hsla?|oklch|oklab|color-mix)\s*\(/i;

  for (const file of cssFiles) {
    const isTokens = path.normalize(file) === tokensPath;
    const rawCss = fs.readFileSync(file, "utf8");
    const decls = parseCssDeclarations(rawCss);

    for (const d of decls) {
      // Gate 1 & Gate 2: View CSS declaration values ONLY (selectors like `#root` never false-positive!)
      if (!isTokens) {
        if (hexColorRe.test(d.value)) {
          violations.push({
            gate: 1,
            file: rel(file),
            line: d.line,
            message: `Raw hex color in view CSS declaration '${d.rawProp}: ${d.value}'`,
          });
        }
        if (rgbFnRe.test(d.value)) {
          violations.push({
            gate: 1,
            file: rel(file),
            line: d.line,
            message: `Raw rgb() in view CSS declaration '${d.rawProp}: ${d.value}'`,
          });
        }
        if (colorFnRe.test(d.value)) {
          violations.push({
            gate: 2,
            file: rel(file),
            line: d.line,
            message: `Raw color function (rgba/hsl/oklch/color-mix) in view CSS '${d.rawProp}: ${d.value}'`,
          });
        }
      }

      // Gate 3: Strict equal-channel neutral gray on ALL `--kr-bg-*` and `--kr-text-*` declarations in ANY CSS file
      if (/^--kr-(?:bg|text)-[a-z0-9-]+$/.test(d.prop)) {
        const neutralErr = checkNeutralTokenValue(d.rawProp, d.value);
        if (neutralErr) {
          violations.push({
            gate: 3,
            file: rel(file),
            line: d.line,
            message: neutralErr,
          });
        }
      }

      // Gate 4: Structured multi-line transition & implicit-all guard
      if (d.prop === "transition" || d.prop === "transition-property") {
        for (const tErr of checkTransitionDeclaration(d.prop, d.value)) {
          violations.push({
            gate: 4,
            file: rel(file),
            line: d.line,
            message: tErr,
          });
        }
      }

      // Gate 7: Structured box-shadow / --kr-shadow-* blur > 20px & unapproved var() guard
      if (d.prop === "box-shadow" || d.prop.startsWith("--kr-shadow-")) {
        for (const sErr of checkShadowDeclaration(d.value)) {
          violations.push({
            gate: 7,
            file: rel(file),
            line: d.line,
            message: sErr,
          });
        }
      }
    }
  }

  // ---- TypeScript AST Gates (5, 8) for TSX ----
  for (const file of tsxFiles) {
    const content = fs.readFileSync(file, "utf8");
    checkTsxAst(file, content, rel(file), violations);
  }

  // ---- HTML Gates (5, 8) for index.html ----
  if (fs.existsSync(htmlFile)) {
    const cleanHtml = stripHtmlComments(fs.readFileSync(htmlFile, "utf8"));
    const selectRe = /<select\b/gi;
    let sm;
    while ((sm = selectRe.exec(cleanHtml)) !== null) {
      violations.push({
        gate: 5,
        file: rel(htmlFile),
        line: lineOfOffset(cleanHtml, sm.index),
        message: "Forbidden raw native <select> in index.html",
      });
    }
    const htmlClickRe = /<(div|span)\b[^>]*\bonclick\s*=/gi;
    let cm;
    while ((cm = htmlClickRe.exec(cleanHtml)) !== null) {
      violations.push({
        gate: 8,
        file: rel(htmlFile),
        line: lineOfOffset(cleanHtml, cm.index),
        message: `Forbidden clickable <${cm[1]} onclick> in index.html`,
      });
    }
  }

  // ---- Gate 6: Emoji pictographs, regional flags & keycaps across src/** AND index.html ----
  const emojiRe = /\p{Extended_Pictographic}|[\u{1F1E6}-\u{1F1FF}]{2}|[0-9#*]\uFE0F?\u20E3/u;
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
          message: `Forbidden Emoji sequence '${m[0]}' found: ${line.trim()}`,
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
