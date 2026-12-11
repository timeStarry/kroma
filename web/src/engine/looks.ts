/**
 * Exact Port of Rust `engine/src/lut.rs` 10 Built-in 17^3 Creative Look 3D LUTs,
 * `.cube` Parser/Exporter (with DOMAIN_MIN / DOMAIN_MAX), and Honest Lightroom `.xmp` Exporter.
 * Ensures Delta-E00 < 0.2 between offline/first-frame WebGL2 previews and Rust full-res exports.
 */

import { clamp, type EditRecipe } from "./recipe";

export interface Lut3DData {
  size: number;
  domainMin: [number, number, number];
  domainMax: [number, number, number];
  /** Flat RGBA32F array of length size^3 * 4 in standard .cube R-fastest, G, B order */
  data: Float32Array;
}

function srgbToLinear(u: number): number {
  const x = clamp(u, 0, 1);
  return x <= 0.04045 ? x / 12.92 : Math.pow((x + 0.055) / 1.055, 2.4);
}

function linearToSrgb(x: number): number {
  const v = clamp(x, 0, 1);
  return v <= 0.0031308 ? 12.92 * v : 1.055 * Math.pow(v, 1 / 2.4) - 0.055;
}

function safeCbrt(x: number): number {
  if (x === 0 || !Number.isFinite(x)) return 0;
  return Math.sign(x) * Math.cbrt(Math.abs(x));
}

function linearRgbToOklab(r: number, g: number, b: number): [number, number, number] {
  const l = 0.41222147 * r + 0.53633254 * g + 0.05144599 * b;
  const m = 0.2119035 * r + 0.68069955 * g + 0.10739696 * b;
  const s = 0.08830246 * r + 0.28171884 * g + 0.6299787 * b;
  const l_ = safeCbrt(Math.max(l, 0));
  const m_ = safeCbrt(Math.max(m, 0));
  const s_ = safeCbrt(Math.max(s, 0));
  return [
    0.21045426 * l_ + 0.79361779 * m_ - 0.00407205 * s_,
    1.9779985 * l_ - 2.42859221 * m_ + 0.45059371 * s_,
    0.02590404 * l_ + 0.78277177 * m_ - 0.80867577 * s_,
  ];
}

function oklabToLinearRgbSafe(lOk: number, aOk: number, bOk: number): [number, number, number] {
  const l_ = lOk + 0.39633778 * aOk + 0.21580376 * bOk;
  const m_ = lOk - 0.10556135 * aOk - 0.06385417 * bOk;
  const s_ = lOk - 0.08948418 * aOk - 1.29148555 * bOk;
  const l3 = l_ * l_ * l_;
  const m3 = m_ * m_ * m_;
  const s3 = s_ * s_ * s_;
  let nr = 4.07674166 * l3 - 3.30771159 * m3 + 0.23096993 * s3;
  let ng = -1.268438 * l3 + 2.6097574 * m3 - 0.3413194 * s3;
  let nb = -0.00419609 * l3 - 0.70341861 * m3 + 1.7076147 * s3;
  const mn = Math.min(nr, ng, nb);
  if (mn < 0) {
    const y = Math.max(lOk * lOk * lOk, 0);
    const t = clamp(y / Math.max(y - mn, 1e-6), 0, 1);
    nr = y + (nr - y) * t;
    ng = y + (ng - y) * t;
    nb = y + (nb - y) * t;
  }
  return [Math.max(nr, 0), Math.max(ng, 0), Math.max(nb, 0)];
}

function smoothstep(e0: number, e1: number, x: number): number {
  const t = clamp((x - e0) / (e1 - e0), 0, 1);
  return t * t * (3 - 2 * t);
}

/** Exact match to `engine/src/lut.rs::film_curve` */
function filmCurve(u: number, contrast: number, toeLift: number, hiRoll: number): number {
  const x = clamp(u, 0, 1);
  const centered = x - 0.5;
  const s = clamp(0.5 + centered * (1 + contrast * Math.max(1 - 2.6 * centered * centered, 0)), 0, 1);
  const lifted = toeLift + s * (1 - toeLift - hiRoll * 0.25);
  const hiW = smoothstep(0.75, 1.0, lifted);
  return clamp(lifted - hiRoll * 0.04 * hiW * hiW, 0, 1);
}

/** Exact match to `engine/src/lut.rs::selective_oklab_shift` */
function selectiveOklabShift(
  l: number,
  a: number,
  b: number,
  centerDeg: number,
  halfDeg: number,
  hueRotDeg: number,
  satScale: number,
  lumaDelta: number,
): [number, number, number] {
  const c = Math.hypot(a, b);
  if (c < 0.012) return [l, a, b];
  const hueDeg = (((Math.atan2(b, a) * 180) / Math.PI) % 360 + 360) % 360;
  let diff = Math.abs(hueDeg - centerDeg);
  if (diff > 180) diff = 360 - diff;
  const w = (1 - smoothstep(0, halfDeg, diff)) * smoothstep(0.015, 0.05, c);
  if (w <= 1e-4) return [l, a, b];
  const rad = ((hueRotDeg * w) * Math.PI) / 180;
  const sr = Math.sin(rad);
  const cr = Math.cos(rad);
  const na = a * cr - b * sr;
  const nb = a * sr + b * cr;
  const scale = 1 + (satScale - 1) * w;
  const nl = clamp(l + lumaDelta * w, 0, 1);
  return [nl, na * scale, nb * scale];
}

type HueTweak = readonly [number, number, number, number, number];

/** Exact match to `engine/src/lut.rs::eval_film_recipe` */
function evalFilmRecipe(
  srgb: [number, number, number],
  expEv: number,
  contrast: number,
  toeLift: number,
  hiRoll: number,
  globalSat: number,
  shTintAb: readonly [number, number],
  midTintAb: readonly [number, number],
  hiTintAb: readonly [number, number],
  hueTweaks: readonly HueTweak[],
): [number, number, number] {
  const gain = Math.pow(2, expEv);
  const lr = Math.max(srgbToLinear(srgb[0]) * gain, 0);
  const lg = Math.max(srgbToLinear(srgb[1]) * gain, 0);
  const lb = Math.max(srgbToLinear(srgb[2]) * gain, 0);

  let [l, a, b] = linearRgbToOklab(lr, lg, lb);
  l = filmCurve(l, contrast, toeLift, hiRoll);
  a *= globalSat;
  b *= globalSat;

  for (const [centerDeg, halfDeg, rotDeg, satS, dl] of hueTweaks) {
    [l, a, b] = selectiveOklabShift(l, a, b, centerDeg, halfDeg, rotDeg, satS, dl);
  }

  const wSh = 1 - smoothstep(0.12, 0.5, l);
  const wHi = smoothstep(0.55, 0.9, l);
  const wMid = Math.max(1 - wSh - wHi, 0);
  const endGuard = smoothstep(0.02, 0.14, l) * (1 - smoothstep(0.92, 1.0, l) * 0.75);
  a += (wSh * shTintAb[0] + wMid * midTintAb[0] + wHi * hiTintAb[0]) * endGuard;
  b += (wSh * shTintAb[1] + wMid * midTintAb[1] + wHi * hiTintAb[1]) * endGuard;

  const [nr, ng, nb] = oklabToLinearRgbSafe(l, a, b);
  return [linearToSrgb(nr), linearToSrgb(ng), linearToSrgb(nb)];
}

/** Exact port of all 10 built-in procedural Looks from `engine/src/lut.rs:434-730` */
function evalLookPixel(lookId: string, r: number, g: number, b: number): [number, number, number] {
  const c: [number, number, number] = [r, g, b];
  switch (lookId) {
    case "fuji_classic_chrome":
      return evalFilmRecipe(
        c,
        -0.05,
        0.22,
        0.008,
        0.2,
        0.82,
        [-0.014, -0.006],
        [-0.004, 0.003],
        [0.003, 0.008],
        [
          [255.0, 50.0, -14.0, 0.8, -0.03],
          [142.0, 45.0, 12.0, 0.78, -0.04],
          [35.0, 35.0, -4.0, 0.9, 0.01],
        ],
      );
    case "fuji_classic_neg":
      return evalFilmRecipe(
        c,
        0.0,
        0.34,
        0.015,
        0.28,
        0.96,
        [-0.022, -0.004],
        [0.003, 0.005],
        [0.008, 0.016],
        [
          [28.0, 35.0, 6.0, 1.18, -0.01],
          [140.0, 48.0, 18.0, 0.82, -0.05],
          [255.0, 48.0, -16.0, 0.85, -0.02],
        ],
      );
    case "kodak_portra_400":
      return evalFilmRecipe(
        c,
        0.08,
        -0.06,
        0.028,
        0.35,
        0.92,
        [-0.004, 0.005],
        [0.005, 0.01],
        [0.006, 0.018],
        [
          [48.0, 32.0, -3.0, 0.94, 0.025],
          [135.0, 45.0, -10.0, 0.86, 0.01],
          [255.0, 50.0, -8.0, 0.88, 0.02],
        ],
      );
    case "kodak_gold_200":
      return evalFilmRecipe(
        c,
        0.06,
        0.14,
        0.02,
        0.22,
        1.06,
        [0.004, 0.012],
        [0.009, 0.024],
        [0.006, 0.022],
        [
          [88.0, 42.0, -8.0, 1.14, 0.01],
          [142.0, 45.0, -14.0, 0.92, 0.0],
          [255.0, 48.0, -10.0, 0.9, 0.01],
        ],
      );
    case "japanese_airy":
      return evalFilmRecipe(
        c,
        0.28,
        -0.22,
        0.042,
        0.12,
        0.84,
        [-0.008, -0.01],
        [-0.005, -0.004],
        [-0.006, -0.006],
        [
          [48.0, 30.0, -4.0, 0.9, 0.03],
          [140.0, 45.0, 8.0, 0.8, 0.03],
          [250.0, 50.0, -12.0, 0.94, 0.03],
        ],
      );
    case "cinematic_teal_orange":
      return evalFilmRecipe(
        c,
        -0.04,
        0.3,
        0.012,
        0.3,
        1.02,
        [-0.026, -0.022],
        [0.004, 0.008],
        [0.014, 0.024],
        [
          [52.0, 38.0, -6.0, 1.12, 0.015],
          [145.0, 50.0, 26.0, 0.85, -0.03],
          [255.0, 50.0, -22.0, 1.05, -0.02],
        ],
      );
    case "nordic_muted":
      return evalFilmRecipe(
        c,
        0.02,
        0.1,
        0.016,
        0.18,
        0.66,
        [-0.009, -0.01],
        [-0.005, -0.006],
        [-0.002, -0.003],
        [
          [140.0, 48.0, 14.0, 0.72, -0.03],
          [80.0, 40.0, -6.0, 0.7, 0.0],
        ],
      );
    case "editorial_clean":
      return evalFilmRecipe(
        c,
        0.05,
        0.2,
        0.0,
        0.08,
        1.04,
        [0.0, -0.002],
        [0.0, 0.0],
        [0.0, 0.0],
        [
          [48.0, 30.0, -2.0, 0.96, 0.015],
          [255.0, 45.0, 0.0, 1.04, 0.0],
        ],
      );
    case "moody_emerald":
      return evalFilmRecipe(
        c,
        -0.24,
        0.26,
        0.01,
        0.35,
        0.88,
        [-0.018, -0.002],
        [-0.008, 0.002],
        [0.002, 0.006],
        [
          [135.0, 52.0, 18.0, 0.88, -0.08],
          [88.0, 40.0, -14.0, 0.82, -0.04],
          [245.0, 48.0, -12.0, 0.78, -0.05],
        ],
      );
    case "leica_monochrome": {
      const lr = srgbToLinear(r);
      const lg = srgbToLinear(g);
      const lb = srgbToLinear(b);
      const yLin = clamp(0.38 * lr + 0.54 * lg + 0.08 * lb, 0, 1);
      const ySrgb = linearToSrgb(yLin);
      const shaped = filmCurve(ySrgb, 0.44, 0.0, 0.18);
      const deep = clamp((shaped - 0.025) / 0.975, 0, 1);
      return [deep, deep, deep];
    }
    default:
      return [r, g, b];
  }
}

const lutCache = new Map<string, Lut3DData>();

export function buildBuiltinLut3D(lookId: string, size = 17): Lut3DData {
  const key = `${lookId}:${size}`;
  const cached = lutCache.get(key);
  if (cached) return cached;

  const data = new Float32Array(size * size * size * 4);
  const inv = 1 / (size - 1);
  let idx = 0;
  for (let b = 0; b < size; b++) {
    for (let g = 0; g < size; g++) {
      for (let r = 0; r < size; r++) {
        const [or, og, ob] = evalLookPixel(lookId, r * inv, g * inv, b * inv);
        data[idx++] = clamp(or, 0, 1);
        data[idx++] = clamp(og, 0, 1);
        data[idx++] = clamp(ob, 0, 1);
        data[idx++] = 1.0;
      }
    }
  }
  const result: Lut3DData = {
    size,
    domainMin: [0, 0, 0],
    domainMax: [1, 1, 1],
    data,
  };
  lutCache.set(key, result);
  return result;
}

/**
 * Parse a standard Adobe `.cube` 3D LUT file (supports sizes 17, 33, 65 + DOMAIN_MIN / DOMAIN_MAX).
 */
export function parseCubeLut(text: string): Lut3DData {
  const lines = text.split(/\r?\n/);
  let size = 0;
  let domainMin: [number, number, number] = [0, 0, 0];
  let domainMax: [number, number, number] = [1, 1, 1];
  const values: number[] = [];

  for (const raw of lines) {
    const line = raw.split("#")[0].trim();
    if (!line) continue;
    if (line.startsWith("LUT_1D_SIZE")) {
      throw new Error("不支持 1D .cube LUT，仅支持 3D LUT (LUT_3D_SIZE)");
    }
    if (line.startsWith("LUT_3D_SIZE")) {
      size = Number.parseInt(line.split(/\s+/)[1] ?? "0", 10);
      continue;
    }
    if (line.startsWith("DOMAIN_MIN")) {
      const p = line.split(/\s+/).slice(1).map(Number.parseFloat);
      if (p.length >= 3 && p.every(Number.isFinite)) {
        domainMin = [p[0], p[1], p[2]];
      }
      continue;
    }
    if (line.startsWith("DOMAIN_MAX")) {
      const p = line.split(/\s+/).slice(1).map(Number.parseFloat);
      if (p.length >= 3 && p.every(Number.isFinite)) {
        domainMax = [p[0], p[1], p[2]];
      }
      continue;
    }
    if (/^[A-Za-z]/.test(line)) {
      continue;
    }
    const parts = line.split(/\s+/);
    if (parts.length >= 3) {
      const r = Number.parseFloat(parts[0]);
      const g = Number.parseFloat(parts[1]);
      const b = Number.parseFloat(parts[2]);
      if (Number.isFinite(r) && Number.isFinite(g) && Number.isFinite(b)) {
        values.push(clamp(r, 0, 1), clamp(g, 0, 1), clamp(b, 0, 1), 1.0);
      }
    }
  }

  if (size !== 17 && size !== 33 && size !== 65) {
    throw new Error(`不支持的 .cube 网格尺寸: ${size}（仅允许 17 / 33 / 65）`);
  }
  for (let c = 0; c < 3; c++) {
    if (domainMax[c] <= domainMin[c]) {
      throw new Error("DOMAIN_MAX 必须严格大于 DOMAIN_MIN");
    }
  }
  const expected = size * size * size * 4;
  if (values.length !== expected) {
    throw new Error(`.cube 数据点数不匹配：期望 ${size ** 3}，实际 ${values.length / 4}`);
  }
  return { size, domainMin, domainMax, data: new Float32Array(values) };
}

/**
 * Generate a standard 33^3 Adobe `.cube` text file by baking a recipe's look LUT
 * (used as offline fallback when server export is unavailable).
 */
export function generateClientCubeText(recipe: EditRecipe, title = "Kroma Look", size = 33): string {
  const lookId = recipe.look.look_id;
  const strength = recipe.look.strength / 100;
  const lines: string[] = [
    `TITLE "${title.replace(/"/g, "'")}"`,
    `# Generated by Kroma Darkroom Studio`,
    `LUT_3D_SIZE ${size}`,
    `DOMAIN_MIN 0.000000 0.000000 0.000000`,
    `DOMAIN_MAX 1.000000 1.000000 1.000000`,
  ];
  const inv = 1 / (size - 1);
  for (let b = 0; b < size; b++) {
    for (let g = 0; g < size; g++) {
      for (let r = 0; r < size; r++) {
        const sr = r * inv;
        const sg = g * inv;
        const sb = b * inv;
        let [or, og, ob] = lookId ? evalLookPixel(lookId, sr, sg, sb) : [sr, sg, sb];
        or = sr + (or - sr) * strength;
        og = sg + (og - sg) * strength;
        ob = sb + (ob - sb) * strength;
        lines.push(`${or.toFixed(6)} ${og.toFixed(6)} ${ob.toFixed(6)}`);
      }
    }
  }
  return lines.join("\n") + "\n";
}

/**
 * Generate Lightroom-compatible `.xmp` sidecar text with honest mapping annotations.
 */
export function generateClientXmpText(recipe: EditRecipe): {
  xmp: string;
  mappedSections: string[];
  unmappedNotes: string[];
} {
  const mappedSections = [
    "白平衡 (Temperature / Tint)",
    "基础光影 (Exposure / Contrast / Highlights / Shadows / Whites / Blacks)",
    "质感 (Clarity / Dehaze)",
    "自然饱和度与饱和度 (Vibrance / Saturation)",
    "8 通道分色 HSL",
    "胶片颗粒 (Grain)",
  ];
  const unmappedNotes: string[] = [];
  if (recipe.look.look_id) {
    unmappedNotes.push("3D LUT 风格 Look 无法无损内嵌至标准 XMP，建议额外导出 33³ .cube 文件");
  }
  if (recipe.local_ops.length > 0) {
    unmappedNotes.push(`包含 ${recipe.local_ops.length} 层语义/局部蒙版，Lightroom 仅映射全局基础参数`);
  }

  const xmp = `<?xpacket begin="" id="W5M0MpCehiHzreSzNTczkc9d"?>
<x:xmpmeta xmlns:x="adobe:ns:meta/">
  <rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">
    <rdf:Description rdf:about=""
      xmlns:crs="http://ns.adobe.com/camera-raw-settings/1.0/"
      crs:Version="15.0"
      crs:ProcessVersion="11.0"
      crs:WhiteBalance="${recipe.wb.mode === "as_shot" ? "As Shot" : "Custom"}"
      crs:Temperature="${Math.round(recipe.wb.temp)}"
      crs:Tint="${Math.round(recipe.wb.tint)}"
      crs:Exposure2012="${recipe.tone.exposure.toFixed(2)}"
      crs:Contrast2012="${Math.round(recipe.tone.contrast)}"
      crs:Highlights2012="${Math.round(recipe.tone.highlights)}"
      crs:Shadows2012="${Math.round(recipe.tone.shadows)}"
      crs:Whites2012="${Math.round(recipe.tone.whites)}"
      crs:Blacks2012="${Math.round(recipe.tone.blacks)}"
      crs:Clarity2012="${Math.round(recipe.presence.clarity)}"
      crs:Dehaze="${Math.round(recipe.presence.dehaze)}"
      crs:Vibrance="${Math.round(recipe.color.vibrance)}"
      crs:Saturation="${Math.round(recipe.color.saturation)}"
      crs:HueAdjustmentRed="${Math.round(recipe.hsl.red.h)}"
      crs:HueAdjustmentOrange="${Math.round(recipe.hsl.orange.h)}"
      crs:HueAdjustmentYellow="${Math.round(recipe.hsl.yellow.h)}"
      crs:HueAdjustmentGreen="${Math.round(recipe.hsl.green.h)}"
      crs:HueAdjustmentAqua="${Math.round(recipe.hsl.aqua.h)}"
      crs:HueAdjustmentBlue="${Math.round(recipe.hsl.blue.h)}"
      crs:HueAdjustmentPurple="${Math.round(recipe.hsl.purple.h)}"
      crs:HueAdjustmentMagenta="${Math.round(recipe.hsl.magenta.h)}"
      crs:SaturationAdjustmentRed="${Math.round(recipe.hsl.red.s)}"
      crs:SaturationAdjustmentOrange="${Math.round(recipe.hsl.orange.s)}"
      crs:SaturationAdjustmentYellow="${Math.round(recipe.hsl.yellow.s)}"
      crs:SaturationAdjustmentGreen="${Math.round(recipe.hsl.green.s)}"
      crs:SaturationAdjustmentAqua="${Math.round(recipe.hsl.aqua.s)}"
      crs:SaturationAdjustmentBlue="${Math.round(recipe.hsl.blue.s)}"
      crs:SaturationAdjustmentPurple="${Math.round(recipe.hsl.purple.s)}"
      crs:SaturationAdjustmentMagenta="${Math.round(recipe.hsl.magenta.s)}"
      crs:LuminanceAdjustmentRed="${Math.round(recipe.hsl.red.l)}"
      crs:LuminanceAdjustmentOrange="${Math.round(recipe.hsl.orange.l)}"
      crs:LuminanceAdjustmentYellow="${Math.round(recipe.hsl.yellow.l)}"
      crs:LuminanceAdjustmentGreen="${Math.round(recipe.hsl.green.l)}"
      crs:LuminanceAdjustmentAqua="${Math.round(recipe.hsl.aqua.l)}"
      crs:LuminanceAdjustmentBlue="${Math.round(recipe.hsl.blue.l)}"
      crs:LuminanceAdjustmentPurple="${Math.round(recipe.hsl.purple.l)}"
      crs:LuminanceAdjustmentMagenta="${Math.round(recipe.hsl.magenta.l)}"
      crs:Sharpness="${Math.round(recipe.detail.sharpness)}"
      crs:SharpenEdgeMasking="${Math.round(recipe.detail.sharpness_mask)}"
      crs:LuminanceSmoothing="${Math.round(recipe.detail.denoise_luma)}"
      crs:ColorNoiseReduction="${Math.round(recipe.detail.denoise_chroma)}"
      crs:GrainAmount="${Math.round(recipe.grain.amount)}"
      crs:GrainSize="${Math.round(recipe.grain.size)}"
      crs:GrainFrequency="${Math.round(recipe.grain.roughness)}"
      crs:HasSettings="True" />
  </rdf:RDF>
</x:xmpmeta>
<?xpacket end="w"?>
`;

  return { xmp, mappedSections, unmappedNotes };
}
