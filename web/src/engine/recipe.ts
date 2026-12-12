/**
 * Kroma EditRecipe v2 Authority Schema, Canonicalizer, Fritsch-Carlson Spline LUT,
 * Parameter Diff Chips, Anti-AI Lock Helpers, and Undo/Redo Stack.
 * Matches `docs/CONTRACTS.md` Section 1 & Section 2 strictly.
 */

export type RegionKind =
  | "sky"
  | "skin"
  | "subject"
  | "foliage"
  | "background"
  | "highlights_zone"
  | "shadows_zone";

export const REGION_KINDS: readonly RegionKind[] = [
  "sky",
  "skin",
  "subject",
  "foliage",
  "background",
  "highlights_zone",
  "shadows_zone",
] as const;

export const REGION_LABELS: Record<RegionKind, string> = {
  sky: "天空",
  skin: "肤色",
  subject: "主体",
  foliage: "绿植",
  background: "背景",
  highlights_zone: "高光区",
  shadows_zone: "暗部区",
};

export type HslBandKey =
  | "red"
  | "orange"
  | "yellow"
  | "green"
  | "aqua"
  | "blue"
  | "purple"
  | "magenta";

export const HSL_BANDS: readonly { key: HslBandKey; label: string; tokenVar: string }[] = [
  { key: "red", label: "红", tokenVar: "--kr-hsl-red" },
  { key: "orange", label: "橙", tokenVar: "--kr-hsl-orange" },
  { key: "yellow", label: "黄", tokenVar: "--kr-hsl-yellow" },
  { key: "green", label: "绿", tokenVar: "--kr-hsl-green" },
  { key: "aqua", label: "青", tokenVar: "--kr-hsl-aqua" },
  { key: "blue", label: "蓝", tokenVar: "--kr-hsl-blue" },
  { key: "purple", label: "紫", tokenVar: "--kr-hsl-purple" },
  { key: "magenta", label: "洋红", tokenVar: "--kr-hsl-magenta" },
] as const;

export type CurveChannelKey = "rgb" | "red" | "green" | "blue";
export type CurvePoint = [number, number];

export interface CropRect {
  x: number;
  y: number;
  width: number;
  height: number;
}

export interface GeometryRecipe {
  crop: CropRect;
  angle: number;
  rotate_90: 0 | 90 | 180 | 270;
  flip_h: boolean;
  flip_v: boolean;
  aspect_preset: string | null;
}

export interface WbRecipe {
  mode: "as_shot" | "auto" | "custom";
  temp: number;
  tint: number;
}

export interface ToneRecipe {
  exposure: number;
  contrast: number;
  highlights: number;
  shadows: number;
  whites: number;
  blacks: number;
}

export interface PresenceRecipe {
  dehaze: number;
  clarity: number;
}

export interface CurveRecipe {
  rgb: CurvePoint[];
  red: CurvePoint[];
  green: CurvePoint[];
  blue: CurvePoint[];
}

export interface ColorWheelValue {
  hue: number;
  sat: number;
  luma: number;
}

export interface ColorGradingRecipe {
  shadows: ColorWheelValue;
  midtones: ColorWheelValue;
  highlights: ColorWheelValue;
  balance: number;
  blending: number;
}

export interface HslBandValue {
  h: number;
  s: number;
  l: number;
}

export type HslRecipe = Record<HslBandKey, HslBandValue>;

export interface ColorRecipe {
  vibrance: number;
  saturation: number;
}

export type LocalTarget =
  | {
      kind: "region";
      region: RegionKind;
      subtract_region?: RegionKind | null;
      feather: number;
    }
  | {
      kind: "radial";
      cx: number;
      cy: number;
      rx: number;
      ry: number;
      rotation: number;
      feather: number;
    }
  | {
      kind: "linear";
      x0: number;
      y0: number;
      x1: number;
      y1: number;
    }
  | {
      kind: "luma_range";
      min: number;
      max: number;
      feather: number;
    }
  | {
      kind: "color_range";
      hue: number;
      hue_width: number;
      min_sat: number;
      feather: number;
    };

export interface LocalAdjust {
  exposure: number;
  contrast: number;
  highlights: number;
  shadows: number;
  temp: number;
  tint: number;
  saturation: number;
  clarity: number;
}

export interface LocalOp {
  id: string;
  name: string;
  enabled: boolean;
  opacity: number;
  invert: boolean;
  target: LocalTarget;
  adjust: LocalAdjust;
}

export interface LookRecipe {
  look_id: string | null;
  strength: number;
}

export interface DetailRecipe {
  sharpness: number;
  sharpness_mask: number;
  denoise_luma: number;
  denoise_chroma: number;
}

export interface GrainRecipe {
  amount: number;
  size: number;
  roughness: number;
}

export interface EditRecipe {
  version: 2;
  geometry: GeometryRecipe;
  wb: WbRecipe;
  tone: ToneRecipe;
  presence: PresenceRecipe;
  curve: CurveRecipe;
  color_grading: ColorGradingRecipe;
  hsl: HslRecipe;
  color: ColorRecipe;
  local_ops: LocalOp[];
  look: LookRecipe;
  detail: DetailRecipe;
  grain: GrainRecipe;
}

export type GradingSectionId =
  | "look"
  | "tone"
  | "wb"
  | "presence"
  | "local_ops"
  | "color_grading"
  | "hsl"
  | "curve"
  | "color"
  | "detail"
  | "grain"
  | "geometry";

export const LOCK_GROUP_LABELS: Record<string, string> = {
  look: "风格 Look",
  tone: "基础光影",
  wb: "白平衡",
  presence: "质感层次",
  local_ops: "局部蒙版",
  color_grading: "三向色轮",
  hsl: "分色 HSL",
  curve: "色调曲线",
  color: "色彩微调",
  detail: "细节锐化",
  grain: "胶片颗粒",
  geometry: "构图裁剪",
  skin: "肤色保护",
};

export interface DiffChip {
  id: string;
  label: string;
  fieldPath: string;
  section: GradingSectionId;
  controlId: string;
  beforeText: string;
  afterText: string;
  deltaText: string;
  impact: number;
  region?: RegionKind;
  localOpId?: string;
  wheelZone?: "shadows" | "midtones" | "highlights";
  hslBand?: HslBandKey;
}

export interface LookCatalogItem {
  id: string;
  name: string;
  category: string;
  mood_tags: string[];
  description: string;
  is_monochrome: boolean;
  lut_size: number;
  is_custom?: boolean;
}

export const BUILTIN_LOOKS: readonly LookCatalogItem[] = [
  {
    id: "fuji_classic_chrome",
    name: "富士经典正片",
    category: "胶片",
    mood_tags: ["纪实", "克制", "青绿"],
    description: "克制低饱和、青绿偏移、微硬暗部、杂志纪实感",
    is_monochrome: false,
    lut_size: 17,
  },
  {
    id: "fuji_classic_neg",
    name: "富士经典负片",
    category: "胶片",
    mood_tags: ["街拍", "高反差", "浓郁"],
    description: "高反差街拍、暗部偏青绿、高光微暖、浓郁红橙",
    is_monochrome: false,
    lut_size: 17,
  },
  {
    id: "kodak_portra_400",
    name: "柯达 Portra 400",
    category: "人像",
    mood_tags: ["人像", "通透", "暖调"],
    description: "细腻通透肤色、柔和暖高光、轻抬黑场、胶片人像经典",
    is_monochrome: false,
    lut_size: 17,
  },
  {
    id: "kodak_gold_200",
    name: "柯达金 200",
    category: "旅拍",
    mood_tags: ["暖金", "日光", "复古"],
    description: "暖金日光氛围、复古琥珀中调、轻松旅拍生活感",
    is_monochrome: false,
    lut_size: 17,
  },
  {
    id: "japanese_airy",
    name: "日系空气清透",
    category: "清新",
    mood_tags: ["日系", "清透", "轻盈"],
    description: "高明度低对比、轻微青白高光、通透肤色、轻盈呼吸感",
    is_monochrome: false,
    lut_size: 17,
  },
  {
    id: "cinematic_teal_orange",
    name: "电影青橙",
    category: "电影",
    mood_tags: ["电影", "青橙", "院线"],
    description: "暗部青蓝沉稳、高光与肤色暖橘分离、院线层次",
    is_monochrome: false,
    lut_size: 17,
  },
  {
    id: "nordic_muted",
    name: "北欧极简低饱",
    category: "建筑",
    mood_tags: ["极简", "冷灰", "静物"],
    description: "退饱和冷灰中性调、克制青松绿、高级建筑与静物",
    is_monochrome: false,
    lut_size: 17,
  },
  {
    id: "editorial_clean",
    name: "商业杂志净透",
    category: "商业",
    mood_tags: ["杂志", "净透", "时尚"],
    description: "精准白平衡、高微观反差、纯净高光、电商与时尚通用",
    is_monochrome: false,
    lut_size: 17,
  },
  {
    id: "moody_emerald",
    name: "深邃森系暗调",
    category: "风光",
    mood_tags: ["森系", "暗调", "情绪"],
    description: "压暗绿叶偏墨绿、低明度厚重阴影、情绪风光与林间",
    is_monochrome: false,
    lut_size: 17,
  },
  {
    id: "leica_monochrome",
    name: "徕卡高反差黑白",
    category: "黑白",
    mood_tags: ["黑白", "银盐", "高反差"],
    description: "银盐质感黑白转换、厚重黑场、高光细腻层次",
    is_monochrome: true,
    lut_size: 17,
  },
] as const;

export function clamp(value: number, min: number, max: number): number {
  if (!Number.isFinite(value)) return min;
  return value < min ? min : value > max ? max : value;
}

const STRICT_DECIMAL_RE = /^[+-]?(?:\d+(?:\.\d*)?|\.\d+)$/;

/**
 * Strict finite decimal parser for inline darkroom numeric inputs.
 * Rejects scientific notation (`1e2`), locale commas (`1,5`), multiple dots (`1.2.3`), etc.
 */
export function parseStrictSliderNumber(raw: string): number | null {
  const trimmed = raw.trim();
  if (!STRICT_DECIMAL_RE.test(trimmed)) return null;
  const parsed = Number(trimmed);
  return Number.isFinite(parsed) ? parsed : null;
}

/**
 * Compute aspect-ratio-compensated normalized `[0..1]` crop rectangle relative to the
 * rotated source image `(rotW, rotH)`, matching Rust `pipeline.rs` and WebGL2 `webgl.ts`.
 */
export function computeAspectCropRect(
  imgW: number,
  imgH: number,
  rotate90: 0 | 90 | 180 | 270,
  targetAspect: number | null,
): CropRect {
  if (targetAspect === null || !Number.isFinite(targetAspect) || targetAspect <= 0) {
    return { x: 0, y: 0, width: 1, height: 1 };
  }
  const safeW = Math.max(1, Number.isFinite(imgW) && imgW > 0 ? imgW : 1);
  const safeH = Math.max(1, Number.isFinite(imgH) && imgH > 0 ? imgH : 1);
  const imgAspect = rotate90 % 180 === 0 ? safeW / safeH : safeH / safeW;

  let cw: number;
  let ch: number;
  if (targetAspect >= imgAspect) {
    cw = 1.0;
    ch = imgAspect / targetAspect;
  } else {
    ch = 1.0;
    cw = targetAspect / imgAspect;
  }
  cw = clamp(cw, 0.05, 1.0);
  ch = clamp(ch, 0.05, 1.0);
  const x = clamp((1 - cw) * 0.5, 0, 1 - cw);
  const y = clamp((1 - ch) * 0.5, 0, 1 - ch);
  return { x, y, width: cw, height: ch };
}

function asNum(v: unknown, fallback: number): number {
  return typeof v === "number" && Number.isFinite(v) ? v : fallback;
}

function asBool(v: unknown, fallback: boolean): boolean {
  return typeof v === "boolean" ? v : fallback;
}

function asObj(v: unknown): Record<string, unknown> {
  return v && typeof v === "object" && !Array.isArray(v)
    ? (v as Record<string, unknown>)
    : {};
}

export function createDefaultLocalAdjust(): LocalAdjust {
  return {
    exposure: 0,
    contrast: 0,
    highlights: 0,
    shadows: 0,
    temp: 0,
    tint: 0,
    saturation: 0,
    clarity: 0,
  };
}

export function createDefaultRecipe(): EditRecipe {
  return {
    version: 2,
    geometry: {
      crop: { x: 0, y: 0, width: 1, height: 1 },
      angle: 0,
      rotate_90: 0,
      flip_h: false,
      flip_v: false,
      aspect_preset: null,
    },
    wb: {
      mode: "as_shot",
      temp: 5500,
      tint: 0,
    },
    tone: {
      exposure: 0,
      contrast: 0,
      highlights: 0,
      shadows: 0,
      whites: 0,
      blacks: 0,
    },
    presence: {
      dehaze: 0,
      clarity: 0,
    },
    curve: {
      rgb: [],
      red: [],
      green: [],
      blue: [],
    },
    color_grading: {
      shadows: { hue: 0, sat: 0, luma: 0 },
      midtones: { hue: 0, sat: 0, luma: 0 },
      highlights: { hue: 0, sat: 0, luma: 0 },
      balance: 0,
      blending: 50,
    },
    hsl: {
      red: { h: 0, s: 0, l: 0 },
      orange: { h: 0, s: 0, l: 0 },
      yellow: { h: 0, s: 0, l: 0 },
      green: { h: 0, s: 0, l: 0 },
      aqua: { h: 0, s: 0, l: 0 },
      blue: { h: 0, s: 0, l: 0 },
      purple: { h: 0, s: 0, l: 0 },
      magenta: { h: 0, s: 0, l: 0 },
    },
    color: {
      vibrance: 0,
      saturation: 0,
    },
    local_ops: [],
    look: {
      look_id: null,
      strength: 100,
    },
    detail: {
      sharpness: 0,
      sharpness_mask: 0,
      denoise_luma: 0,
      denoise_chroma: 0,
    },
    grain: {
      amount: 0,
      size: 25,
      roughness: 50,
    },
  };
}

export function cloneRecipe(recipe: EditRecipe): EditRecipe {
  return structuredClone(recipe);
}

function sanitizeCurvePoints(raw: unknown): CurvePoint[] {
  if (!Array.isArray(raw) || raw.length < 2) return [];
  const pts: CurvePoint[] = [];
  for (const item of raw) {
    if (Array.isArray(item) && item.length >= 2) {
      const x = clamp(asNum(item[0], 0), 0, 1);
      const y = clamp(asNum(item[1], 0), 0, 1);
      pts.push([x, y]);
    }
  }
  if (pts.length < 2) return [];
  // Stable sort by X; when duplicate X exists, keep the latest Y (matches Rust recipe.rs)
  pts.sort((a, b) => a[0] - b[0]);
  const dedup: CurvePoint[] = [pts[0]];
  for (let i = 1; i < pts.length; i++) {
    if (pts[i][0] > dedup[dedup.length - 1][0] + 1e-4) {
      if (dedup.length < 16) dedup.push(pts[i]);
    } else {
      dedup[dedup.length - 1] = pts[i];
    }
  }
  if (dedup.length < 2) return [];
  return dedup;
}

function isRegionKind(v: unknown): v is RegionKind {
  return typeof v === "string" && (REGION_KINDS as readonly string[]).includes(v);
}

function sanitizeLocalTarget(raw: unknown): LocalTarget {
  const o = asObj(raw);
  const kind = o.kind;
  if (kind === "radial") {
    return {
      kind: "radial",
      cx: clamp(asNum(o.cx, 0.5), -0.5, 1.5),
      cy: clamp(asNum(o.cy, 0.5), -0.5, 1.5),
      rx: clamp(asNum(o.rx, 0.3), 0.01, 2.0),
      ry: clamp(asNum(o.ry, 0.3), 0.01, 2.0),
      rotation: clamp(asNum(o.rotation, 0), -180, 180),
      feather: clamp(asNum(o.feather, 50), 0, 100),
    };
  }
  if (kind === "linear") {
    return {
      kind: "linear",
      x0: clamp(asNum(o.x0, 0.5), -1, 2),
      y0: clamp(asNum(o.y0, 0.0), -1, 2),
      x1: clamp(asNum(o.x1, 0.5), -1, 2),
      y1: clamp(asNum(o.y1, 0.5), -1, 2),
    };
  }
  if (kind === "luma_range") {
    const min = clamp(asNum(o.min, 0.0), 0, 1);
    const max = clamp(asNum(o.max, 1.0), min, 1);
    return {
      kind: "luma_range",
      min,
      max,
      feather: clamp(asNum(o.feather, 0.15), 0, 0.5),
    };
  }
  if (kind === "color_range") {
    const hueRaw = asNum(o.hue, 0) % 360;
    return {
      kind: "color_range",
      hue: hueRaw < 0 ? hueRaw + 360 : hueRaw,
      hue_width: clamp(asNum(o.hue_width, 40), 5, 180),
      min_sat: clamp(asNum(o.min_sat, 0.05), 0, 1),
      feather: clamp(asNum(o.feather, 0.25), 0, 1),
    };
  }
  const region: RegionKind = isRegionKind(o.region) ? o.region : "sky";
  const sub = isRegionKind(o.subtract_region) ? o.subtract_region : null;
  return {
    kind: "region",
    region,
    subtract_region: sub,
    feather: clamp(asNum(o.feather, 0.2), 0, 1),
  };
}

function sanitizeWheel(raw: unknown): ColorWheelValue {
  const o = asObj(raw);
  const h = asNum(o.hue, 0) % 360;
  return {
    hue: h < 0 ? h + 360 : h,
    sat: clamp(asNum(o.sat, 0), 0, 100),
    luma: clamp(asNum(o.luma, 0), -100, 100),
  };
}

/**
 * Canonicalize any partial / untrusted JSON into a strictly valid EditRecipe v2
 * matching all bounds in `docs/CONTRACTS.md`.
 */
export function canonicalizeRecipe(input?: unknown): EditRecipe {
  const d = createDefaultRecipe();
  const root = asObj(input);

  // Geometry
  const geo = asObj(root.geometry);
  const cropRaw = asObj(geo.crop);
  const cropW = clamp(asNum(cropRaw.width, 1), 0.05, 1);
  const cropH = clamp(asNum(cropRaw.height, 1), 0.05, 1);
  const cropX = clamp(asNum(cropRaw.x, 0), 0, 1 - cropW);
  const cropY = clamp(asNum(cropRaw.y, 0), 0, 1 - cropH);
  const rotRaw = Math.round(asNum(geo.rotate_90, 0) / 90) * 90;
  const rotNorm = (((rotRaw % 360) + 360) % 360) as 0 | 90 | 180 | 270;
  d.geometry = {
    crop: { x: cropX, y: cropY, width: cropW, height: cropH },
    angle: clamp(asNum(geo.angle, 0), -45, 45),
    rotate_90: rotNorm,
    flip_h: asBool(geo.flip_h, false),
    flip_v: asBool(geo.flip_v, false),
    aspect_preset: typeof geo.aspect_preset === "string" ? geo.aspect_preset : null,
  };

  // White balance
  const wb = asObj(root.wb);
  const wbMode =
    wb.mode === "as_shot" || wb.mode === "auto" || wb.mode === "custom"
      ? wb.mode
      : "as_shot";
  d.wb = {
    mode: wbMode,
    temp: clamp(asNum(wb.temp, 5500), 2000, 20000),
    tint: clamp(asNum(wb.tint, 0), -150, 150),
  };

  // Tone
  const tone = asObj(root.tone);
  d.tone = {
    exposure: clamp(asNum(tone.exposure, 0), -5, 5),
    contrast: clamp(asNum(tone.contrast, 0), -100, 100),
    highlights: clamp(asNum(tone.highlights, 0), -100, 100),
    shadows: clamp(asNum(tone.shadows, 0), -100, 100),
    whites: clamp(asNum(tone.whites, 0), -100, 100),
    blacks: clamp(asNum(tone.blacks, 0), -100, 100),
  };

  // Presence
  const presence = asObj(root.presence);
  d.presence = {
    dehaze: clamp(asNum(presence.dehaze, 0), -100, 100),
    clarity: clamp(asNum(presence.clarity, 0), -100, 100),
  };

  // Curve
  const curve = asObj(root.curve);
  d.curve = {
    rgb: sanitizeCurvePoints(curve.rgb),
    red: sanitizeCurvePoints(curve.red),
    green: sanitizeCurvePoints(curve.green),
    blue: sanitizeCurvePoints(curve.blue),
  };

  // Color grading
  const cg = asObj(root.color_grading);
  d.color_grading = {
    shadows: sanitizeWheel(cg.shadows),
    midtones: sanitizeWheel(cg.midtones),
    highlights: sanitizeWheel(cg.highlights),
    balance: clamp(asNum(cg.balance, 0), -100, 100),
    blending: clamp(asNum(cg.blending, 50), 0, 100),
  };

  // HSL
  const hsl = asObj(root.hsl);
  for (const band of HSL_BANDS) {
    const b = asObj(hsl[band.key]);
    d.hsl[band.key] = {
      h: clamp(asNum(b.h, 0), -100, 100),
      s: clamp(asNum(b.s, 0), -100, 100),
      l: clamp(asNum(b.l, 0), -100, 100),
    };
  }

  // Color
  const color = asObj(root.color);
  d.color = {
    vibrance: clamp(asNum(color.vibrance, 0), -100, 100),
    saturation: clamp(asNum(color.saturation, 0), -100, 100),
  };

  // Local ops (max 8)
  if (Array.isArray(root.local_ops)) {
    d.local_ops = root.local_ops.slice(0, 8).map((item, idx) => {
      const o = asObj(item);
      const adj = asObj(o.adjust);
      const target = sanitizeLocalTarget(o.target);
      const defaultName =
        target.kind === "region"
          ? `${REGION_LABELS[target.region]}调整`
          : `局部层 ${idx + 1}`;
      return {
        id: typeof o.id === "string" && o.id.trim() ? o.id.trim() : `loc_${idx + 1}`,
        name: typeof o.name === "string" && o.name.trim() ? o.name.trim() : defaultName,
        enabled: asBool(o.enabled, true),
        opacity: clamp(asNum(o.opacity, 100), 0, 100),
        invert: asBool(o.invert, false),
        target,
        adjust: {
          exposure: clamp(asNum(adj.exposure, 0), -4, 4),
          contrast: clamp(asNum(adj.contrast, 0), -100, 100),
          highlights: clamp(asNum(adj.highlights, 0), -100, 100),
          shadows: clamp(asNum(adj.shadows, 0), -100, 100),
          temp: clamp(asNum(adj.temp, 0), -100, 100),
          tint: clamp(asNum(adj.tint, 0), -100, 100),
          saturation: clamp(asNum(adj.saturation, 0), -100, 100),
          clarity: clamp(asNum(adj.clarity, 0), -100, 100),
        },
      };
    });
  }

  // Look
  const look = asObj(root.look);
  d.look = {
    look_id: typeof look.look_id === "string" && look.look_id.trim() ? look.look_id.trim() : null,
    strength: clamp(asNum(look.strength, 100), 0, 100),
  };

  // Detail
  const detail = asObj(root.detail);
  d.detail = {
    sharpness: clamp(asNum(detail.sharpness, 0), 0, 100),
    sharpness_mask: clamp(asNum(detail.sharpness_mask, 0), 0, 100),
    denoise_luma: clamp(asNum(detail.denoise_luma, 0), 0, 100),
    denoise_chroma: clamp(asNum(detail.denoise_chroma, 0), 0, 100),
  };

  // Grain
  const grain = asObj(root.grain);
  d.grain = {
    amount: clamp(asNum(grain.amount, 0), 0, 100),
    size: clamp(asNum(grain.size, 25), 10, 100),
    roughness: clamp(asNum(grain.roughness, 50), 0, 100),
  };

  return d;
}

/**
 * Sparse serialization outputting only non-default sections/fields matching CONTRACTS.md.
 */
export function serializeSparseRecipe(recipe: EditRecipe): Record<string, unknown> {
  const def = createDefaultRecipe();
  const out: Record<string, unknown> = { version: 2 };

  const diffObj = (
    cur: Record<string, unknown>,
    base: Record<string, unknown>,
  ): Record<string, unknown> | undefined => {
    const res: Record<string, unknown> = {};
    let has = false;
    for (const key of Object.keys(cur)) {
      const a = cur[key];
      const b = base[key];
      if (JSON.stringify(a) !== JSON.stringify(b)) {
        res[key] = a;
        has = true;
      }
    }
    return has ? res : undefined;
  };

  const sections: (keyof Omit<EditRecipe, "version">)[] = [
    "geometry",
    "wb",
    "tone",
    "presence",
    "curve",
    "color_grading",
    "hsl",
    "color",
    "look",
    "detail",
    "grain",
  ];

  for (const s of sections) {
    const delta = diffObj(
      recipe[s] as unknown as Record<string, unknown>,
      def[s] as unknown as Record<string, unknown>,
    );
    if (delta) out[s] = delta;
  }

  if (recipe.local_ops.length > 0) {
    out.local_ops = recipe.local_ops;
  }

  return out;
}

/**
 * Exact Fritsch-Carlson Monotone Cubic Hermite Spline 256-entry LUT builder.
 * Identical to Rust `engine/src/pipeline.rs` Stage 6 curve evaluation.
 */
export function buildMonotoneCurveLut(points: readonly CurvePoint[]): Float32Array {
  const lut = new Float32Array(256);
  if (!points || points.length < 2) {
    for (let i = 0; i < 256; i++) lut[i] = i / 255;
    return lut;
  }

  // Sort and deduplicate strictly increasing X (keeping latest Y, matching Rust recipe.rs)
  const sorted = [...points]
    .map(([x, y]): CurvePoint => [clamp(x, 0, 1), clamp(y, 0, 1)])
    .sort((a, b) => a[0] - b[0]);

  const pts: CurvePoint[] = [sorted[0]];
  for (let i = 1; i < sorted.length; i++) {
    if (sorted[i][0] > pts[pts.length - 1][0] + 1e-5) {
      pts.push(sorted[i]);
    } else {
      pts[pts.length - 1] = sorted[i];
    }
  }
  const n = pts.length;
  if (n < 2) {
    for (let i = 0; i < 256; i++) lut[i] = i / 255;
    return lut;
  }

  const h = new Float64Array(n - 1);
  const delta = new Float64Array(n - 1);
  for (let i = 0; i < n - 1; i++) {
    h[i] = pts[i + 1][0] - pts[i][0];
    delta[i] = (pts[i + 1][1] - pts[i][1]) / h[i];
  }

  const m = new Float64Array(n);
  m[0] = delta[0];
  m[n - 1] = delta[n - 2];
  for (let i = 1; i < n - 1; i++) {
    if (delta[i - 1] * delta[i] <= 0) {
      m[i] = 0;
    } else {
      m[i] = 0.5 * (delta[i - 1] + delta[i]);
    }
  }

  // Fritsch-Carlson monotonicity clamp
  for (let i = 0; i < n - 1; i++) {
    if (Math.abs(delta[i]) < 1e-12) {
      m[i] = 0;
      m[i + 1] = 0;
    } else {
      const alpha = m[i] / delta[i];
      const beta = m[i + 1] / delta[i];
      const magSq = alpha * alpha + beta * beta;
      if (magSq > 9.0) {
        const tau = 3.0 / Math.sqrt(magSq);
        m[i] = tau * alpha * delta[i];
        m[i + 1] = tau * beta * delta[i];
      }
    }
  }

  let seg = 0;
  for (let i = 0; i < 256; i++) {
    const x = i / 255;
    if (x <= pts[0][0]) {
      lut[i] = clamp(pts[0][1], 0, 1);
      continue;
    }
    if (x >= pts[n - 1][0]) {
      lut[i] = clamp(pts[n - 1][1], 0, 1);
      continue;
    }
    while (seg < n - 2 && x > pts[seg + 1][0]) seg++;
    const dx = h[seg];
    const t = (x - pts[seg][0]) / dx;
    const t2 = t * t;
    const t3 = t2 * t;
    const h00 = 2 * t3 - 3 * t2 + 1;
    const h10 = t3 - 2 * t2 + t;
    const h01 = -2 * t3 + 3 * t2;
    const h11 = t3 - t2;
    const y =
      h00 * pts[seg][1] +
      h10 * dx * m[seg] +
      h01 * pts[seg + 1][1] +
      h11 * dx * m[seg + 1];
    lut[i] = clamp(y, 0, 1);
  }

  return lut;
}

export function isSectionModified(recipe: EditRecipe, section: GradingSectionId): boolean {
  const def = createDefaultRecipe();
  return JSON.stringify(recipe[section]) !== JSON.stringify(def[section]);
}

function fmtSigned(v: number, digits = 0, unit = ""): string {
  const s = v > 0 ? `+${v.toFixed(digits)}` : v.toFixed(digits);
  return `${s}${unit}`;
}

/**
 * Compute sorted Parameter Diff Chips between two recipes (highest impact first).
 * Supports bi-directional linking to right-panel controls & region mask hover preview.
 */
export function diffRecipes(
  before: EditRecipe,
  after: EditRecipe,
  looks: readonly LookCatalogItem[] = BUILTIN_LOOKS,
): DiffChip[] {
  const chips: DiffChip[] = [];

  // Look
  if (
    before.look.look_id !== after.look.look_id ||
    (after.look.look_id && Math.abs(before.look.strength - after.look.strength) >= 1)
  ) {
    const lookName = (id: string | null) =>
      id ? looks.find((l) => l.id === id)?.name ?? id : "无风格";
    chips.push({
      id: "look.look_id",
      label: after.look.look_id ? `风格 ${lookName(after.look.look_id)}` : "移除风格",
      fieldPath: "look.look_id",
      section: "look",
      controlId: "ctrl-look-strength",
      beforeText: `${lookName(before.look.look_id)} ${Math.round(before.look.strength)}%`,
      afterText: `${lookName(after.look.look_id)} ${Math.round(after.look.strength)}%`,
      deltaText: after.look.look_id ? `${Math.round(after.look.strength)}%` : "清除",
      impact: 95,
    });
  }

  // Tone scalar specs
  const toneSpecs: [keyof ToneRecipe, string, number, number, string][] = [
    ["exposure", "曝光", 0.04, 30, " EV"],
    ["contrast", "对比度", 1, 1.0, ""],
    ["highlights", "高光", 1, 0.9, ""],
    ["shadows", "阴影", 1, 0.9, ""],
    ["whites", "白色", 1, 0.75, ""],
    ["blacks", "黑色", 1, 0.75, ""],
  ];
  for (const [k, label, eps, weight, unit] of toneSpecs) {
    const d = after.tone[k] - before.tone[k];
    if (Math.abs(d) >= eps) {
      const digits = k === "exposure" ? 2 : 0;
      chips.push({
        id: `tone.${k}`,
        label: `${label} ${fmtSigned(d, digits, unit)}`,
        fieldPath: `tone.${k}`,
        section: "tone",
        controlId: `ctrl-tone-${k}`,
        beforeText: `${before.tone[k].toFixed(digits)}${unit}`,
        afterText: `${after.tone[k].toFixed(digits)}${unit}`,
        deltaText: fmtSigned(d, digits, unit),
        impact: Math.abs(d) * weight,
      });
    }
  }

  // WB
  const dTemp = after.wb.temp - before.wb.temp;
  if (Math.abs(dTemp) >= 25) {
    chips.push({
      id: "wb.temp",
      label: `色温 ${Math.round(after.wb.temp)}K`,
      fieldPath: "wb.temp",
      section: "wb",
      controlId: "ctrl-wb-temp",
      beforeText: `${Math.round(before.wb.temp)}K`,
      afterText: `${Math.round(after.wb.temp)}K`,
      deltaText: `${dTemp > 0 ? "+" : ""}${Math.round(dTemp)}K`,
      impact: Math.min(80, Math.abs(dTemp) / 18),
    });
  }
  const dTint = after.wb.tint - before.wb.tint;
  if (Math.abs(dTint) >= 1) {
    chips.push({
      id: "wb.tint",
      label: `色调 ${fmtSigned(dTint, 0)}`,
      fieldPath: "wb.tint",
      section: "wb",
      controlId: "ctrl-wb-tint",
      beforeText: `${Math.round(before.wb.tint)}`,
      afterText: `${Math.round(after.wb.tint)}`,
      deltaText: fmtSigned(dTint, 0),
      impact: Math.abs(dTint) * 0.85,
    });
  }

  // Presence
  const dClarity = after.presence.clarity - before.presence.clarity;
  if (Math.abs(dClarity) >= 1) {
    chips.push({
      id: "presence.clarity",
      label: `清晰度 ${fmtSigned(dClarity, 0)}`,
      fieldPath: "presence.clarity",
      section: "presence",
      controlId: "ctrl-presence-clarity",
      beforeText: `${Math.round(before.presence.clarity)}`,
      afterText: `${Math.round(after.presence.clarity)}`,
      deltaText: fmtSigned(dClarity, 0),
      impact: Math.abs(dClarity) * 0.8,
    });
  }
  const dDehaze = after.presence.dehaze - before.presence.dehaze;
  if (Math.abs(dDehaze) >= 1) {
    chips.push({
      id: "presence.dehaze",
      label: `去雾 ${fmtSigned(dDehaze, 0)}`,
      fieldPath: "presence.dehaze",
      section: "presence",
      controlId: "ctrl-presence-dehaze",
      beforeText: `${Math.round(before.presence.dehaze)}`,
      afterText: `${Math.round(after.presence.dehaze)}`,
      deltaText: fmtSigned(dDehaze, 0),
      impact: Math.abs(dDehaze) * 0.85,
    });
  }

  // Color
  const dVib = after.color.vibrance - before.color.vibrance;
  if (Math.abs(dVib) >= 1) {
    chips.push({
      id: "color.vibrance",
      label: `自然饱和 ${fmtSigned(dVib, 0)}`,
      fieldPath: "color.vibrance",
      section: "color",
      controlId: "ctrl-color-vibrance",
      beforeText: `${Math.round(before.color.vibrance)}`,
      afterText: `${Math.round(after.color.vibrance)}`,
      deltaText: fmtSigned(dVib, 0),
      impact: Math.abs(dVib) * 0.7,
    });
  }
  const dSat = after.color.saturation - before.color.saturation;
  if (Math.abs(dSat) >= 1) {
    chips.push({
      id: "color.saturation",
      label: `饱和度 ${fmtSigned(dSat, 0)}`,
      fieldPath: "color.saturation",
      section: "color",
      controlId: "ctrl-color-saturation",
      beforeText: `${Math.round(before.color.saturation)}`,
      afterText: `${Math.round(after.color.saturation)}`,
      deltaText: fmtSigned(dSat, 0),
      impact: Math.abs(dSat) * 0.75,
    });
  }

  // Color grading wheels
  const wheelKeys: ["shadows" | "midtones" | "highlights", string][] = [
    ["shadows", "阴影色轮"],
    ["midtones", "中间调色轮"],
    ["highlights", "高光色轮"],
  ];
  for (const [wk, wLabel] of wheelKeys) {
    const bw = before.color_grading[wk];
    const aw = after.color_grading[wk];
    if (
      Math.abs(aw.sat - bw.sat) >= 1 ||
      Math.abs(aw.luma - bw.luma) >= 1 ||
      (aw.sat > 0 && Math.abs(aw.hue - bw.hue) >= 2)
    ) {
      chips.push({
        id: `color_grading.${wk}`,
        label: `${wLabel} ${Math.round(aw.hue)}°/${Math.round(aw.sat)}%`,
        fieldPath: `color_grading.${wk}`,
        section: "color_grading",
        controlId: `ctrl-cg-${wk}`,
        beforeText: `H${Math.round(bw.hue)}° S${Math.round(bw.sat)} L${Math.round(bw.luma)}`,
        afterText: `H${Math.round(aw.hue)}° S${Math.round(aw.sat)} L${Math.round(aw.luma)}`,
        deltaText: `S${Math.round(aw.sat)}`,
        impact: Math.abs(aw.sat - bw.sat) * 0.9 + Math.abs(aw.luma - bw.luma) * 0.6 + 10,
        wheelZone: wk,
      });
    }
  }

  // HSL aggregated by modified band
  for (const band of HSL_BANDS) {
    const b = before.hsl[band.key];
    const a = after.hsl[band.key];
    const diffMag = Math.abs(a.h - b.h) + Math.abs(a.s - b.s) + Math.abs(a.l - b.l);
    if (diffMag >= 2) {
      chips.push({
        id: `hsl.${band.key}`,
        label: `${band.label}色 HSL`,
        fieldPath: `hsl.${band.key}`,
        section: "hsl",
        controlId: `ctrl-hsl-${band.key}`,
        beforeText: `H${Math.round(b.h)} S${Math.round(b.s)} L${Math.round(b.l)}`,
        afterText: `H${Math.round(a.h)} S${Math.round(a.s)} L${Math.round(a.l)}`,
        deltaText: `${band.label}色微调`,
        impact: diffMag * 0.55,
        hslBand: band.key,
      });
    }
  }

  // Curve
  if (JSON.stringify(before.curve) !== JSON.stringify(after.curve)) {
    chips.push({
      id: "curve.rgb",
      label: "色调曲线调整",
      fieldPath: "curve",
      section: "curve",
      controlId: "ctrl-curve-editor",
      beforeText: `${before.curve.rgb.length} 点`,
      afterText: `${after.curve.rgb.length} 点`,
      deltaText: "曲线更新",
      impact: 42,
    });
  }

  // Local ops (aggregated per layer, carries semantic region for hover mask fade-in)
  for (const op of after.local_ops) {
    const prev = before.local_ops.find((p) => p.id === op.id);
    if (!prev || JSON.stringify(prev) !== JSON.stringify(op)) {
      const region = op.target.kind === "region" ? op.target.region : undefined;
      const summaryBits: string[] = [];
      if (Math.abs(op.adjust.exposure) >= 0.05) {
        summaryBits.push(`曝光 ${fmtSigned(op.adjust.exposure, 2)}`);
      }
      if (Math.abs(op.adjust.highlights) >= 1) {
        summaryBits.push(`高光 ${fmtSigned(op.adjust.highlights, 0)}`);
      }
      if (Math.abs(op.adjust.shadows) >= 1) {
        summaryBits.push(`阴影 ${fmtSigned(op.adjust.shadows, 0)}`);
      }
      if (Math.abs(op.adjust.temp) >= 1) {
        summaryBits.push(`色温 ${fmtSigned(op.adjust.temp, 0)}`);
      }
      if (Math.abs(op.adjust.saturation) >= 1) {
        summaryBits.push(`饱和 ${fmtSigned(op.adjust.saturation, 0)}`);
      }
      if (Math.abs(op.adjust.clarity) >= 1) {
        summaryBits.push(`清晰 ${fmtSigned(op.adjust.clarity, 0)}`);
      }
      const desc = summaryBits.slice(0, 2).join(" · ") || `${Math.round(op.opacity)}%`;
      chips.push({
        id: `local.${op.id}`,
        label: `${op.name}: ${desc}`,
        fieldPath: `local_ops.${op.id}`,
        section: "local_ops",
        controlId: `ctrl-local-${op.id}`,
        beforeText: prev ? "已有局部层" : "新增局部层",
        afterText: `${op.name} (${desc})`,
        deltaText: desc,
        impact: 72 + Math.abs(op.adjust.exposure) * 20,
        region,
        localOpId: op.id,
      });
    }
  }

  // Detail & Grain
  const dSharp = after.detail.sharpness - before.detail.sharpness;
  if (Math.abs(dSharp) >= 1) {
    chips.push({
      id: "detail.sharpness",
      label: `锐化 ${fmtSigned(dSharp, 0)}`,
      fieldPath: "detail.sharpness",
      section: "detail",
      controlId: "ctrl-detail-sharpness",
      beforeText: `${Math.round(before.detail.sharpness)}`,
      afterText: `${Math.round(after.detail.sharpness)}`,
      deltaText: fmtSigned(dSharp, 0),
      impact: Math.abs(dSharp) * 0.45,
    });
  }
  const dGrain = after.grain.amount - before.grain.amount;
  if (Math.abs(dGrain) >= 1) {
    chips.push({
      id: "grain.amount",
      label: `胶片颗粒 ${fmtSigned(dGrain, 0)}`,
      fieldPath: "grain.amount",
      section: "grain",
      controlId: "ctrl-grain-amount",
      beforeText: `${Math.round(before.grain.amount)}`,
      afterText: `${Math.round(after.grain.amount)}`,
      deltaText: fmtSigned(dGrain, 0),
      impact: Math.abs(dGrain) * 0.5,
    });
  }

  chips.sort((a, b) => b.impact - a.impact);
  return chips;
}

/**
 * Local bounded Undo/Redo history stack with drag coalescing.
 */
export class RecipeHistory {
  private entries: EditRecipe[] = [];
  private cursor = -1;
  private lastPushAt = 0;
  private lastCoalesceKey: string | null = null;
  private readonly maxEntries: number;

  constructor(initial: EditRecipe, maxEntries = 100) {
    this.maxEntries = maxEntries;
    this.entries = [cloneRecipe(initial)];
    this.cursor = 0;
  }

  get current(): EditRecipe {
    return cloneRecipe(this.entries[this.cursor]);
  }

  get canUndo(): boolean {
    return this.cursor > 0;
  }

  get canRedo(): boolean {
    return this.cursor < this.entries.length - 1;
  }

  get size(): number {
    return this.entries.length;
  }

  push(next: EditRecipe, coalesceKey?: string): void {
    const now = Date.now();
    const snap = cloneRecipe(next);

    if (
      coalesceKey &&
      this.lastCoalesceKey === coalesceKey &&
      now - this.lastPushAt < 450 &&
      this.cursor > 0
    ) {
      this.entries[this.cursor] = snap;
      this.lastPushAt = now;
      return;
    }

    // Truncate redo tail
    if (this.cursor < this.entries.length - 1) {
      this.entries = this.entries.slice(0, this.cursor + 1);
    }

    this.entries.push(snap);
    if (this.entries.length > this.maxEntries) {
      this.entries.shift();
    }
    this.cursor = this.entries.length - 1;
    this.lastPushAt = now;
    this.lastCoalesceKey = coalesceKey ?? null;
  }

  undo(): EditRecipe | null {
    if (!this.canUndo) return null;
    this.cursor--;
    this.lastCoalesceKey = null;
    return this.current;
  }

  redo(): EditRecipe | null {
    if (!this.canRedo) return null;
    this.cursor++;
    this.lastCoalesceKey = null;
    return this.current;
  }

  reset(initial: EditRecipe): void {
    this.entries = [cloneRecipe(initial)];
    this.cursor = 0;
    this.lastCoalesceKey = null;
    this.lastPushAt = 0;
  }
}

export function formatLockLabel(lockKey: string, localOps: readonly LocalOp[] = []): string {
  if (lockKey in LOCK_GROUP_LABELS) return LOCK_GROUP_LABELS[lockKey];
  if (lockKey.startsWith("local_ops:") || lockKey.startsWith("local:")) {
    const id = lockKey.startsWith("local_ops:")
      ? lockKey.slice("local_ops:".length)
      : lockKey.slice("local:".length);
    const op = localOps.find((o) => o.id === id);
    return op ? `局部·${op.name}` : `局部层 ${id}`;
  }
  const top = lockKey.split(".")[0];
  if (top in LOCK_GROUP_LABELS) return `${LOCK_GROUP_LABELS[top]} (${lockKey})`;
  return lockKey;
}

export function toggleFieldLock(locks: readonly string[], key: string): string[] {
  if (locks.includes(key)) {
    return locks.filter((k) => k !== key);
  }
  return [...locks, key];
}

/**
 * Real-time AI Grading Blend interpolation (`amount` in `0.0..1.5`, i.e. 0%..150%).
 * Zero latency, zero tokens: linearly blends/extrapolates continuous grading parameters
 * between `base` (pre-AI recipe) and `target` (AI-committed recipe), strictly canonicalized.
 */
export function blendRecipes(base: EditRecipe, target: EditRecipe, amount: number): EditRecipe {
  const t = clamp(amount, 0, 1.5);
  if (t <= 1e-4) return cloneRecipe(base);
  if (Math.abs(t - 1) <= 1e-4) return cloneRecipe(target);

  const lerp = (a: number, b: number) => a + (b - a) * t;
  const lerpHue = (a: number, b: number) => {
    const diff = ((b - a + 540) % 360) - 180;
    return (((a + diff * t) % 360) + 360) % 360;
  };

  const out = cloneRecipe(target);

  out.wb = {
    mode: t < 0.05 ? base.wb.mode : target.wb.mode,
    temp: lerp(base.wb.temp, target.wb.temp),
    tint: lerp(base.wb.tint, target.wb.tint),
  };

  out.tone = {
    exposure: lerp(base.tone.exposure, target.tone.exposure),
    contrast: lerp(base.tone.contrast, target.tone.contrast),
    highlights: lerp(base.tone.highlights, target.tone.highlights),
    shadows: lerp(base.tone.shadows, target.tone.shadows),
    whites: lerp(base.tone.whites, target.tone.whites),
    blacks: lerp(base.tone.blacks, target.tone.blacks),
  };

  out.presence = {
    dehaze: lerp(base.presence.dehaze, target.presence.dehaze),
    clarity: lerp(base.presence.clarity, target.presence.clarity),
  };

  const blendCurveChannel = (
    bPts: readonly CurvePoint[],
    tPts: readonly CurvePoint[],
  ): CurvePoint[] => {
    if (bPts.length < 2 && tPts.length < 2) return [];
    const bLut = buildMonotoneCurveLut(bPts);
    const tLut = buildMonotoneCurveLut(tPts);
    const xs = new Set<number>([0, 0.25, 0.5, 0.75, 1]);
    for (const [x] of bPts) xs.add(Number(x.toFixed(3)));
    for (const [x] of tPts) xs.add(Number(x.toFixed(3)));
    const sortedX = [...xs].sort((a, b) => a - b).slice(0, 16);
    const evalLut = (lut: Float32Array, x: number) => {
      const f = clamp(x, 0, 1) * 255;
      const i0 = Math.floor(f);
      const i1 = Math.min(255, i0 + 1);
      return lut[i0] + (lut[i1] - lut[i0]) * (f - i0);
    };
    return sortedX.map((x) => [x, clamp(lerp(evalLut(bLut, x), evalLut(tLut, x)), 0, 1)]);
  };

  out.curve = {
    rgb: blendCurveChannel(base.curve.rgb, target.curve.rgb),
    red: blendCurveChannel(base.curve.red, target.curve.red),
    green: blendCurveChannel(base.curve.green, target.curve.green),
    blue: blendCurveChannel(base.curve.blue, target.curve.blue),
  };

  const blendWheel = (bw: ColorWheelValue, tw: ColorWheelValue): ColorWheelValue => ({
    hue: bw.sat < 0.5 ? tw.hue : tw.sat < 0.5 ? bw.hue : lerpHue(bw.hue, tw.hue),
    sat: lerp(bw.sat, tw.sat),
    luma: lerp(bw.luma, tw.luma),
  });

  out.color_grading = {
    shadows: blendWheel(base.color_grading.shadows, target.color_grading.shadows),
    midtones: blendWheel(base.color_grading.midtones, target.color_grading.midtones),
    highlights: blendWheel(base.color_grading.highlights, target.color_grading.highlights),
    balance: lerp(base.color_grading.balance, target.color_grading.balance),
    blending: lerp(base.color_grading.blending, target.color_grading.blending),
  };

  for (const band of HSL_BANDS) {
    const b = base.hsl[band.key];
    const tg = target.hsl[band.key];
    out.hsl[band.key] = {
      h: lerp(b.h, tg.h),
      s: lerp(b.s, tg.s),
      l: lerp(b.l, tg.l),
    };
  }

  out.color = {
    vibrance: lerp(base.color.vibrance, target.color.vibrance),
    saturation: lerp(base.color.saturation, target.color.saturation),
  };

  if (target.look.look_id === base.look.look_id) {
    out.look = {
      look_id: target.look.look_id,
      strength: lerp(base.look.strength, target.look.strength),
    };
  } else if (target.look.look_id) {
    out.look = {
      look_id: target.look.look_id,
      strength: clamp(target.look.strength * t, 0, 100),
    };
  } else {
    out.look = {
      look_id: t < 0.99 ? base.look.look_id : null,
      strength: clamp(base.look.strength * (1 - t), 0, 100),
    };
  }

  out.local_ops = target.local_ops.map((op) => {
    const prev = base.local_ops.find((p) => p.id === op.id);
    if (!prev) {
      return {
        ...structuredClone(op),
        opacity: clamp(op.opacity * Math.min(t, 1), 0, 100),
        adjust: {
          exposure: op.adjust.exposure * t,
          contrast: op.adjust.contrast * t,
          highlights: op.adjust.highlights * t,
          shadows: op.adjust.shadows * t,
          temp: op.adjust.temp * t,
          tint: op.adjust.tint * t,
          saturation: op.adjust.saturation * t,
          clarity: op.adjust.clarity * t,
        },
      };
    }
    return {
      ...structuredClone(op),
      opacity: lerp(prev.opacity, op.opacity),
      adjust: {
        exposure: lerp(prev.adjust.exposure, op.adjust.exposure),
        contrast: lerp(prev.adjust.contrast, op.adjust.contrast),
        highlights: lerp(prev.adjust.highlights, op.adjust.highlights),
        shadows: lerp(prev.adjust.shadows, op.adjust.shadows),
        temp: lerp(prev.adjust.temp, op.adjust.temp),
        tint: lerp(prev.adjust.tint, op.adjust.tint),
        saturation: lerp(prev.adjust.saturation, op.adjust.saturation),
        clarity: lerp(prev.adjust.clarity, op.adjust.clarity),
      },
    };
  });

  out.detail = {
    sharpness: lerp(base.detail.sharpness, target.detail.sharpness),
    sharpness_mask: lerp(base.detail.sharpness_mask, target.detail.sharpness_mask),
    denoise_luma: lerp(base.detail.denoise_luma, target.detail.denoise_luma),
    denoise_chroma: lerp(base.detail.denoise_chroma, target.detail.denoise_chroma),
  };

  out.grain = {
    amount: lerp(base.grain.amount, target.grain.amount),
    size: lerp(base.grain.size, target.grain.size),
    roughness: lerp(base.grain.roughness, target.grain.roughness),
  };

  return canonicalizeRecipe(out);
}

/**
 * Filter a candidate recipe against active anti-AI locks, preserving locked sections from `base`.
 * Supports canonical `local_ops:<id>` prefix (matching Go server) and legacy `local:<id>`.
 */
export function enforceFieldLocks(
  base: EditRecipe,
  candidate: EditRecipe,
  lockedFields: readonly string[],
): { recipe: EditRecipe; blocked: string[] } {
  const out = cloneRecipe(candidate);
  const blocked: string[] = [];

  const checkGroup = <K extends keyof Omit<EditRecipe, "version">>(key: K) => {
    if (lockedFields.includes(key)) {
      if (JSON.stringify(base[key]) !== JSON.stringify(out[key])) {
        out[key] = structuredClone(base[key]);
        blocked.push(key);
      }
    }
  };

  checkGroup("geometry");
  checkGroup("wb");
  checkGroup("tone");
  checkGroup("presence");
  checkGroup("curve");
  checkGroup("color_grading");
  checkGroup("hsl");
  checkGroup("color");
  checkGroup("look");
  checkGroup("detail");
  checkGroup("grain");
  checkGroup("local_ops");

  // Individual local layer locks: canonical "local_ops:<id>" (plus legacy "local:<id>")
  for (const lockKey of lockedFields) {
    let id = "";
    if (lockKey.startsWith("local_ops:")) id = lockKey.slice("local_ops:".length);
    else if (lockKey.startsWith("local:")) id = lockKey.slice("local:".length);
    else continue;

    const baseOp = base.local_ops.find((op) => op.id === id);
    if (!baseOp) continue;
    const idx = out.local_ops.findIndex((op) => op.id === id);
    if (idx === -1) {
      if (out.local_ops.length < 8) {
        out.local_ops.push(structuredClone(baseOp));
      }
      blocked.push(lockKey);
    } else if (JSON.stringify(out.local_ops[idx]) !== JSON.stringify(baseOp)) {
      out.local_ops[idx] = structuredClone(baseOp);
      blocked.push(lockKey);
    }
  }

  return { recipe: out, blocked };
}
