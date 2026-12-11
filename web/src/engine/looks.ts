/**
 * Built-in 17^3 Creative Look 3D LUT Generator, `.cube` Parser/Exporter,
 * and Honest Lightroom-Compatible `.xmp` Sidecar Exporter.
 */

import { clamp, type EditRecipe } from "./recipe";

export interface Lut3DData {
  size: number;
  /** Flat RGBA32F array of length size^3 * 4 in standard .cube R-fastest, G, B order */
  data: Float32Array;
}

function luma709(r: number, g: number, b: number): number {
  return 0.2126 * r + 0.7152 * g + 0.0722 * b;
}

function sCurve(x: number, strength: number): number {
  const s = x * x * (3 - 2 * x);
  return clamp(x + (s - x) * strength, 0, 1);
}

function liftGammaGain(x: number, lift: number, gamma: number, gain: number): number {
  const lifted = clamp(x * gain + lift * (1 - x), 0, 1);
  return clamp(Math.pow(lifted, 1 / Math.max(gamma, 0.2)), 0, 1);
}

function mixSat(r: number, g: number, b: number, sat: number): [number, number, number] {
  const y = luma709(r, g, b);
  return [
    clamp(y + (r - y) * sat, 0, 1),
    clamp(y + (g - y) * sat, 0, 1),
    clamp(y + (b - y) * sat, 0, 1),
  ];
}

function evalLookPixel(lookId: string, r: number, g: number, b: number): [number, number, number] {
  const y = luma709(r, g, b);
  const sh = Math.pow(1 - y, 1.8);
  const hi = Math.pow(y, 1.8);
  const mid = 4 * y * (1 - y);

  switch (lookId) {
    case "fuji_classic_chrome": {
      let [nr, ng, nb] = mixSat(r, g, b, 0.82);
      nr = sCurve(nr, 0.26);
      ng = sCurve(ng, 0.24);
      nb = sCurve(nb, 0.22);
      // Slight cyan-green shift in shadows & muted warm midtones
      nr = clamp(nr - 0.018 * sh + 0.012 * hi, 0, 1);
      ng = clamp(ng + 0.01 * sh + 0.005 * mid, 0, 1);
      nb = clamp(nb + 0.022 * sh - 0.014 * hi, 0, 1);
      return [liftGammaGain(nr, 0.012, 0.96, 0.99), liftGammaGain(ng, 0.014, 0.97, 0.99), liftGammaGain(nb, 0.018, 0.98, 0.98)];
    }
    case "fuji_classic_neg": {
      let nr = sCurve(r, 0.42);
      let ng = sCurve(g, 0.38);
      let nb = sCurve(b, 0.34);
      // Classic Neg signature: teal-green shadows, warm highlights, punchy reds
      nr = clamp(nr - 0.028 * sh + 0.024 * hi + 0.015 * Math.max(r - g, 0), 0, 1);
      ng = clamp(ng + 0.014 * sh + 0.008 * hi, 0, 1);
      nb = clamp(nb + 0.026 * sh - 0.022 * hi, 0, 1);
      return mixSat(nr, ng, nb, 1.06);
    }
    case "kodak_portra_400": {
      // Soft lifted blacks, warm glowing highlights, refined pastel skin
      let nr = liftGammaGain(r, 0.028, 1.04, 1.01);
      let ng = liftGammaGain(g, 0.024, 1.02, 1.0);
      let nb = liftGammaGain(b, 0.026, 0.98, 0.97);
      nr = clamp(nr + 0.016 * hi + 0.008 * mid, 0, 1);
      ng = clamp(ng + 0.008 * hi, 0, 1);
      nb = clamp(nb - 0.014 * hi + 0.006 * sh, 0, 1);
      return mixSat(sCurve(nr, 0.14), sCurve(ng, 0.14), sCurve(nb, 0.12), 0.93);
    }
    case "kodak_gold_200": {
      let nr = liftGammaGain(r, 0.02, 1.03, 1.03);
      let ng = liftGammaGain(g, 0.016, 1.01, 1.0);
      let nb = liftGammaGain(b, 0.012, 0.94, 0.94);
      nr = clamp(nr + 0.025 * mid + 0.022 * hi, 0, 1);
      ng = clamp(ng + 0.012 * mid + 0.01 * hi, 0, 1);
      nb = clamp(nb - 0.024 * mid - 0.018 * hi, 0, 1);
      return mixSat(sCurve(nr, 0.22), sCurve(ng, 0.2), sCurve(nb, 0.18), 1.08);
    }
    case "japanese_airy": {
      let nr = liftGammaGain(r, 0.045, 1.12, 1.02);
      let ng = liftGammaGain(g, 0.052, 1.13, 1.02);
      let nb = liftGammaGain(b, 0.062, 1.14, 1.03);
      nr = clamp(nr - 0.012 * hi, 0, 1);
      ng = clamp(ng + 0.004 * hi, 0, 1);
      nb = clamp(nb + 0.018 * hi + 0.012 * sh, 0, 1);
      return mixSat(nr, ng, nb, 0.84);
    }
    case "cinematic_teal_orange": {
      let nr = sCurve(r, 0.34);
      let ng = sCurve(g, 0.32);
      let nb = sCurve(b, 0.3);
      nr = clamp(nr - 0.036 * sh + 0.032 * hi + 0.018 * mid, 0, 1);
      ng = clamp(ng + 0.012 * sh + 0.006 * hi, 0, 1);
      nb = clamp(nb + 0.046 * sh - 0.032 * hi, 0, 1);
      return mixSat(nr, ng, nb, 1.04);
    }
    case "nordic_muted": {
      let [nr, ng, nb] = mixSat(r, g, b, 0.68);
      nr = liftGammaGain(nr, 0.02, 0.98, 0.98);
      ng = liftGammaGain(ng, 0.024, 0.99, 0.99);
      nb = liftGammaGain(nb, 0.03, 1.0, 1.0);
      return [sCurve(nr, 0.16), sCurve(ng, 0.16), sCurve(nb, 0.15)];
    }
    case "editorial_clean": {
      let nr = sCurve(r, 0.22);
      let ng = sCurve(g, 0.22);
      let nb = sCurve(b, 0.22);
      nr = liftGammaGain(nr, 0.004, 1.02, 1.01);
      ng = liftGammaGain(ng, 0.004, 1.02, 1.01);
      nb = liftGammaGain(nb, 0.006, 1.02, 1.01);
      return mixSat(nr, ng, nb, 1.03);
    }
    case "moody_emerald": {
      let nr = liftGammaGain(r, 0.006, 0.88, 0.96);
      let ng = liftGammaGain(g, 0.014, 0.92, 0.97);
      let nb = liftGammaGain(b, 0.012, 0.9, 0.95);
      // Push foliage greens deeper and cooler
      const greenness = Math.max(g - Math.max(r, b), 0);
      nr = clamp(nr - 0.025 * sh - 0.04 * greenness, 0, 1);
      ng = clamp(ng + 0.008 * sh - 0.03 * greenness, 0, 1);
      nb = clamp(nb + 0.016 * sh + 0.03 * greenness, 0, 1);
      return mixSat(sCurve(nr, 0.3), sCurve(ng, 0.28), sCurve(nb, 0.28), 0.88);
    }
    case "leica_monochrome": {
      // Classic yellow-orange filter silver-halide B&W weighting
      const mono = clamp(0.32 * r + 0.56 * g + 0.12 * b, 0, 1);
      const toned = sCurve(liftGammaGain(mono, 0.006, 0.94, 1.02), 0.45);
      return [toned, toned, toned];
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
        data[idx++] = or;
        data[idx++] = og;
        data[idx++] = ob;
        data[idx++] = 1.0;
      }
    }
  }
  const result = { size, data };
  lutCache.set(key, result);
  return result;
}

/**
 * Parse a standard Adobe `.cube` 3D LUT file (supports sizes 17, 33, 65).
 */
export function parseCubeLut(text: string): Lut3DData {
  const lines = text.split(/\r?\n/);
  let size = 0;
  const values: number[] = [];

  for (const raw of lines) {
    const line = raw.trim();
    if (!line || line.startsWith("#")) continue;
    if (line.startsWith("LUT_3D_SIZE")) {
      size = Number.parseInt(line.split(/\s+/)[1] ?? "0", 10);
      continue;
    }
    if (
      line.startsWith("TITLE") ||
      line.startsWith("DOMAIN_MIN") ||
      line.startsWith("DOMAIN_MAX")
    ) {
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
  const expected = size * size * size * 4;
  if (values.length !== expected) {
    throw new Error(`.cube 数据点数不匹配：期望 ${size ** 3}，实际 ${values.length / 4}`);
  }
  return { size, data: new Float32Array(values) };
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
    `DOMAIN_MIN 0.0 0.0 0.0`,
    `DOMAIN_MAX 1.0 1.0 1.0`,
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
