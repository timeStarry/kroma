/**
 * Local Deterministic Tier 0a / Standalone Sandbox Agent Fallback
 * Allows testing full darkroom AI collaboration, lock enforcement, Parameter Diff Chips,
 * and 3-Variant blind selection locally even when `kromad` is not running.
 */

import {
  BUILTIN_LOOKS,
  canonicalizeRecipe,
  cloneRecipe,
  createDefaultLocalAdjust,
  createDefaultRecipe,
  diffRecipes,
  enforceFieldLocks,
  type DiffChip,
  type EditRecipe,
} from "./recipe";
import type { AgentRunMode, CriticReport, VariantCandidate } from "../api/client";

export interface LocalAgentResult {
  routeTier: "tier_0a" | "tier_1_variants" | "tier_1_standard";
  summary: string;
  recipe?: EditRecipe;
  variants?: VariantCandidate[];
  blockedLockedFields: string[];
  critic: CriticReport | null;
  diffChips: DiffChip[];
  toolSteps: { name: string; detail: string; ms: number }[];
}

export function runLocalDeterministicAgent(
  prompt: string,
  mode: AgentRunMode,
  baseRecipe: EditRecipe,
  lockedFields: readonly string[],
): LocalAgentResult {
  const q = prompt.trim();
  const lower = q.toLowerCase();

  // Variant generation mode
  if (mode === "variants" || /3\s*方案|多方案|盲选|三套|对比方案/.test(q)) {
    const rawSpecs: { id: string; label: string; hint: string; build: (r: EditRecipe) => EditRecipe }[] = [
      {
        id: "var_editorial",
        label: "方案 A · 通透杂志感",
        hint: "精准白平衡 + 微观反差 + 商业净透",
        build: (r) => {
          const n = cloneRecipe(r);
          n.look = { look_id: "editorial_clean", strength: 78 };
          n.tone.exposure = Number((n.tone.exposure + 0.15).toFixed(2));
          n.tone.highlights = Math.max(-100, n.tone.highlights - 18);
          n.tone.shadows = Math.min(100, n.tone.shadows + 22);
          n.presence.clarity = Math.min(100, n.presence.clarity + 12);
          return canonicalizeRecipe(n);
        },
      },
      {
        id: "var_fuji_chrome",
        label: "方案 B · 富士纪实胶片",
        hint: "克制低饱青绿暗部 + 细腻胶片颗粒",
        build: (r) => {
          const n = cloneRecipe(r);
          n.look = { look_id: "fuji_classic_chrome", strength: 88 };
          n.tone.contrast = Math.min(100, n.tone.contrast + 14);
          n.color.saturation = Math.max(-100, n.color.saturation - 8);
          n.grain = { amount: 22, size: 28, roughness: 52 };
          return canonicalizeRecipe(n);
        },
      },
      {
        id: "var_portra_warm",
        label: "方案 C · 暖光胶片人像",
        hint: "Portra 400 柔和暖高光 + 轻抬黑场",
        build: (r) => {
          const n = cloneRecipe(r);
          n.look = { look_id: "kodak_portra_400", strength: 86 };
          n.wb.temp = Math.min(20000, n.wb.temp + 280);
          n.tone.blacks = Math.min(100, n.tone.blacks + 14);
          n.tone.highlights = Math.max(-100, n.tone.highlights - 14);
          return canonicalizeRecipe(n);
        },
      },
    ];

    const blockedAll = new Set<string>();
    const variants: VariantCandidate[] = rawSpecs.map((spec, idx) => {
      const built = spec.build(baseRecipe);
      const { recipe: guarded, blocked } = enforceFieldLocks(baseRecipe, built, lockedFields);
      blocked.forEach((b) => blockedAll.add(b));
      return {
        candidate_id: `${spec.id}_${Date.now()}_${idx}`,
        label: spec.label,
        style_hint: spec.hint,
        recipe: guarded,
        critic: null,
        diff_chips: diffRecipes(baseRecipe, guarded, BUILTIN_LOOKS),
      };
    });

    return {
      routeTier: "tier_1_variants",
      summary: "已生成 3 组差异化调色方案，按键盘 1/2/3 可在舞台瞬切预览，确认后点击「采用并提交分支」。",
      variants,
      blockedLockedFields: [...blockedAll],
      critic: null,
      diffChips: [],
      toolSteps: [
        { name: "PRE_PERCEIVE", detail: "光学统计与语义区域载入完成", ms: 18 },
        { name: "generate_variants", detail: "并行构建 3 组候选配方（离线预览模式未执行服务端 Critic）", ms: 42 },
      ],
    };
  }

  let next = cloneRecipe(baseRecipe);
  let summary = "";

  // Zero-quota optical baseline auto-correction
  if (mode === "baseline" || /光学自动纠偏|自动纠偏/.test(q)) {
    next.tone.highlights = Math.max(-100, next.tone.highlights - 18);
    next.tone.shadows = Math.min(100, next.tone.shadows + 24);
    next.tone.contrast = Math.min(100, next.tone.contrast + 6);
    next.presence.clarity = Math.min(100, next.presence.clarity + 8);
    next.detail.denoise_luma = Math.max(next.detail.denoise_luma, 18);
    next.detail.denoise_chroma = Math.max(next.detail.denoise_chroma, 24);
    const canonical = canonicalizeRecipe(next);
    const { recipe: guarded, blocked } = enforceFieldLocks(baseRecipe, canonical, lockedFields);
    return {
      routeTier: "tier_0a",
      summary: "已完成光学自动纠偏：动态范围平衡、微反差增强与温和降噪（0 额度）。",
      recipe: guarded,
      blockedLockedFields: blocked,
      critic: null,
      diffChips: diffRecipes(baseRecipe, guarded, BUILTIN_LOOKS),
      toolSteps: [
        { name: "PRE_PERCEIVE", detail: "计算曝光/白平衡/暗部噪声统计基线", ms: 10 },
        {
          name: "auto_baseline",
          detail:
            blocked.length > 0
              ? `已执行光学基线纠偏并保留锁定模块 (${blocked.join(", ")})`
              : "已应用 0 额度光学动态范围纠偏与温和降噪",
          ms: 14,
        },
      ],
    };
  }

  // Deterministic edits
  if (!q) {
    // Zero-prompt one-click auto-enhance
    next.tone.exposure += 0.12;
    next.tone.highlights -= 20;
    next.tone.shadows += 24;
    next.tone.contrast += 8;
    next.presence.clarity += 10;
    next.color.vibrance += 10;
    next.detail.denoise_luma = Math.max(next.detail.denoise_luma, 16);
    next.detail.denoise_chroma = Math.max(next.detail.denoise_chroma, 22);
    if (!next.look.look_id) {
      next.look = { look_id: "editorial_clean", strength: 64 };
    }
    summary = "已完成一键自动精修：动态范围平衡、通透对比与温和降噪。";
  } else if (/复位|重置|还原原片|清零/.test(q)) {
    next = createDefaultRecipe();
    summary = "已复位为默认原片参数。";
  } else {
    const applied: string[] = [];

    // Explicit exposure delta: e.g. "曝光 +0.3" or "提亮"
    const expMatch = q.match(/曝光\s*([+-]?\d+(?:\.\d+)?)/);
    if (expMatch) {
      next.tone.exposure += Number.parseFloat(expMatch[1]);
      applied.push(`曝光 ${expMatch[1]} EV`);
    } else if (/提亮|亮一点/.test(q)) {
      next.tone.exposure += 0.35;
      applied.push("曝光 +0.35 EV");
    } else if (/压暗(?!天空)|暗一点/.test(q)) {
      next.tone.exposure -= 0.3;
      applied.push("曝光 -0.30 EV");
    }

    // Explicit temp: e.g. "色温 5600"
    const tempMatch = q.match(/色温\s*(\d{4,5})/);
    if (tempMatch) {
      next.wb.mode = "custom";
      next.wb.temp = Number.parseFloat(tempMatch[1]);
      applied.push(`色温 ${tempMatch[1]}K`);
    } else if (/去黄|偏冷|冷一点/.test(q)) {
      next.wb.mode = "custom";
      next.wb.temp -= 480;
      next.hsl.yellow.s -= 18;
      next.hsl.orange.s -= 6;
      applied.push("校正黄偏并保护肤色");
    } else if (/暖一点|暖调|夕阳/.test(q)) {
      next.wb.mode = "custom";
      next.wb.temp += 520;
      applied.push("色温微暖");
    }

    // Sky semantic local op
    if (/天空/.test(q)) {
      const existing = next.local_ops.find(
        (o) => o.target.kind === "region" && o.target.region === "sky",
      );
      if (existing) {
        existing.adjust.exposure = Math.max(-4, existing.adjust.exposure - 0.55);
        existing.adjust.highlights = Math.max(-100, existing.adjust.highlights - 24);
        existing.adjust.clarity = Math.min(100, existing.adjust.clarity + 12);
      } else {
        next.local_ops.push({
          id: `loc_sky_${Date.now().toString(36)}`,
          name: "天空压暗",
          enabled: true,
          opacity: 100,
          invert: false,
          target: { kind: "region", region: "sky", subtract_region: null, feather: 0.25 },
          adjust: {
            ...createDefaultLocalAdjust(),
            exposure: -0.6,
            highlights: -28,
            temp: -12,
            clarity: 14,
          },
        });
      }
      applied.push("天空语义压暗拉层次");
    }

    // Remove grain
    if (/去颗粒|关闭颗粒|不要颗粒/.test(q)) {
      next.grain.amount = 0;
      applied.push("移除胶片颗粒");
    } else if (/颗粒/.test(q)) {
      next.grain.amount = 28;
      applied.push("增加胶片颗粒");
    }

    // Look matching
    if (/富士.*负|classic\s*neg/.test(lower)) {
      next.look = { look_id: "fuji_classic_neg", strength: 85 };
      applied.push("应用富士经典负片");
    } else if (/富士|胶片|classic\s*chrome/.test(lower)) {
      next.look = { look_id: "fuji_classic_chrome", strength: 84 };
      applied.push("应用富士经典正片");
    } else if (/portra|柯达人像|人像/.test(lower)) {
      next.look = { look_id: "kodak_portra_400", strength: 84 };
      applied.push("应用柯达 Portra 400");
    } else if (/日系|清透|空气/.test(lower)) {
      next.look = { look_id: "japanese_airy", strength: 82 };
      next.tone.exposure += 0.2;
      next.tone.contrast -= 10;
      applied.push("应用日系空气清透");
    } else if (/电影|青橙/.test(lower)) {
      next.look = { look_id: "cinematic_teal_orange", strength: 82 };
      applied.push("应用电影青橙");
    } else if (/黑白|徕卡|mono/.test(lower)) {
      next.look = { look_id: "leica_monochrome", strength: 100 };
      applied.push("应用徕卡高反差黑白");
    } else if (/森系|墨绿/.test(lower)) {
      next.look = { look_id: "moody_emerald", strength: 86 };
      applied.push("应用深邃森系暗调");
    } else if (/杂志|通透|干净|商业/.test(lower)) {
      next.look = { look_id: "editorial_clean", strength: 76 };
      next.tone.highlights -= 16;
      next.tone.shadows += 20;
      next.presence.clarity += 10;
      applied.push("应用通透杂志感基底");
    }

    // Fallback tasteful enhancement if general prompt
    if (applied.length === 0) {
      next.tone.exposure += 0.15;
      next.tone.highlights -= 18;
      next.tone.shadows += 22;
      next.tone.contrast += 8;
      next.presence.clarity += 10;
      next.color.vibrance += 12;
      if (!next.look.look_id) {
        next.look = { look_id: "editorial_clean", strength: 68 };
      }
      applied.push("光学动态范围平衡与通透增强");
    }

    summary = `已完成本地确定性调色：${applied.join("、")}。`;
  }

  const canonical = canonicalizeRecipe(next);
  const { recipe: guarded, blocked } = enforceFieldLocks(baseRecipe, canonical, lockedFields);
  const chips = diffRecipes(baseRecipe, guarded, BUILTIN_LOOKS);

  return {
    routeTier: "tier_0a",
    summary,
    recipe: guarded,
    blockedLockedFields: blocked,
    critic: null,
    diffChips: chips,
    toolSteps: [
      { name: "PRE_PERCEIVE", detail: "读取当前配方、语义区域统计与生效锁表", ms: 12 },
      {
        name: "propose_recipe",
        detail:
          blocked.length > 0
            ? `已拦截锁定字段 (${blocked.join(", ")})（离线模式未执行服务端 Critic）`
            : "本地确定性调色已应用（离线模式未执行服务端 Critic）",
        ms: 26,
      },
    ],
  };
}
