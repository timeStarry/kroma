/**
 * 3 Built-in Studio Calibration Sample Scenes (Empty State One-Click Experience).
 * Synthesizes photographic tonal ranges, skin tones, sky, foliage, and matching
 * 8-bit semantic region masks locally on 2D canvas with zero external network dependency.
 */

import type { RegionKind } from "./recipe";

export interface RegionMeta {
  id: RegionKind;
  area_pct: number;
  confidence: number;
  mean_luma: number;
  clip_pct: number;
  hue_deg: number;
  chroma: number;
}

export interface SamplePhotoSpec {
  id: string;
  title: string;
  subtitle: string;
  cameraMeta: string;
  iso: number;
  evBias: number;
  cct: number;
}

export const BUILTIN_SAMPLES: readonly SamplePhotoSpec[] = [
  {
    id: "sample_coast_portrait",
    title: "海滨暮光人像",
    subtitle: "暖调肤色 · 晚霞高光 · 海平面天空",
    cameraMeta: "35mm · f/2.0 · 1/500s · ISO 160",
    iso: 160,
    evBias: -0.2,
    cct: 5800,
  },
  {
    id: "sample_urban_arch",
    title: "高反差建筑街景",
    subtitle: "冷峻几何 · 玻璃幕墙高光 · 深阴影",
    cameraMeta: "28mm · f/5.6 · 1/1000s · ISO 100",
    iso: 100,
    evBias: 0.35,
    cct: 5100,
  },
  {
    id: "sample_forest_sunbeam",
    title: "森系林间逆光",
    subtitle: "茂密绿植 · 丁达尔雾气 · 暗部层次",
    cameraMeta: "50mm · f/2.8 · 1/320s · ISO 400",
    iso: 400,
    evBias: -0.45,
    cct: 6200,
  },
] as const;

export interface GeneratedSampleBundle {
  spec: SamplePhotoSpec;
  imageCanvas: HTMLCanvasElement;
  thumbDataUrl: string;
  masks: Partial<Record<RegionKind, { width: number; height: number; data: Uint8Array }>>;
  regions: RegionMeta[];
}

function smoothstep(e0: number, e1: number, x: number): number {
  const t = Math.max(0, Math.min(1, (x - e0) / (e1 - e0)));
  return t * t * (3 - 2 * t);
}

/**
 * Generate a rich photographic test scene + aligned semantic masks on demand.
 */
export function generateSamplePhoto(sampleId: string, width = 1280, height = 854): GeneratedSampleBundle {
  const spec = BUILTIN_SAMPLES.find((s) => s.id === sampleId) ?? BUILTIN_SAMPLES[0];

  const canvas = document.createElement("canvas");
  canvas.width = width;
  canvas.height = height;
  const ctx = canvas.getContext("2d")!;

  const mw = 256;
  const mh = Math.round((256 * height) / width);
  const skyMask = new Uint8Array(mw * mh);
  const skinMask = new Uint8Array(mw * mh);
  const subjectMask = new Uint8Array(mw * mh);
  const foliageMask = new Uint8Array(mw * mh);
  const bgMask = new Uint8Array(mw * mh);
  const hiMask = new Uint8Array(mw * mh);
  const shMask = new Uint8Array(mw * mh);

  if (spec.id === "sample_coast_portrait") {
    // Rich dusk sky gradient
    const skyGrad = ctx.createLinearGradient(0, 0, 0, height * 0.58);
    skyGrad.addColorStop(0, "rgb(42, 68, 108)");
    skyGrad.addColorStop(0.45, "rgb(98, 118, 146)");
    skyGrad.addColorStop(0.82, "rgb(208, 166, 132)");
    skyGrad.addColorStop(1, "rgb(240, 206, 164)");
    ctx.fillStyle = skyGrad;
    ctx.fillRect(0, 0, width, height * 0.58);

    // Sun glow
    const sunGrad = ctx.createRadialGradient(
      width * 0.24,
      height * 0.44,
      10,
      width * 0.24,
      height * 0.44,
      width * 0.32,
    );
    sunGrad.addColorStop(0, "rgba(255, 246, 224, 0.96)");
    sunGrad.addColorStop(0.35, "rgba(248, 204, 152, 0.52)");
    sunGrad.addColorStop(1, "rgba(248, 204, 152, 0)");
    ctx.fillStyle = sunGrad;
    ctx.fillRect(0, 0, width, height * 0.7);

    // Ocean & horizon reflections
    const seaGrad = ctx.createLinearGradient(0, height * 0.56, 0, height);
    seaGrad.addColorStop(0, "rgb(64, 86, 108)");
    seaGrad.addColorStop(0.35, "rgb(40, 62, 82)");
    seaGrad.addColorStop(1, "rgb(24, 34, 46)");
    ctx.fillStyle = seaGrad;
    ctx.fillRect(0, height * 0.56, width, height * 0.44);

    // Distant headland & foliage bank
    ctx.fillStyle = "rgb(46, 62, 48)";
    ctx.beginPath();
    ctx.moveTo(0, height * 0.57);
    ctx.quadraticCurveTo(width * 0.18, height * 0.49, width * 0.36, height * 0.56);
    ctx.lineTo(0, height * 0.59);
    ctx.closePath();
    ctx.fill();

    // Foreground portrait silhouette + realistic skin-tone bust & sunlit rim
    // Coat / torso
    const coatGrad = ctx.createLinearGradient(width * 0.42, height * 0.52, width * 0.72, height);
    coatGrad.addColorStop(0, "rgb(68, 60, 56)");
    coatGrad.addColorStop(1, "rgb(30, 28, 30)");
    ctx.fillStyle = coatGrad;
    ctx.beginPath();
    ctx.ellipse(width * 0.57, height * 0.88, width * 0.16, height * 0.34, 0, Math.PI, 0);
    ctx.fill();

    // Warm realistic portrait head & neck skin-tone sphere shading
    const skinGrad = ctx.createRadialGradient(
      width * 0.54,
      height * 0.39,
      width * 0.015,
      width * 0.57,
      height * 0.42,
      width * 0.095,
    );
    skinGrad.addColorStop(0, "rgb(232, 188, 158)");
    skinGrad.addColorStop(0.55, "rgb(198, 146, 118)");
    skinGrad.addColorStop(1, "rgb(132, 88, 70)");
    ctx.fillStyle = skinGrad;
    ctx.beginPath();
    ctx.ellipse(width * 0.57, height * 0.42, width * 0.068, height * 0.125, -0.05, 0, Math.PI * 2);
    ctx.fill();
    ctx.fillRect(width * 0.545, height * 0.51, width * 0.05, height * 0.09);

    // Hair crown
    ctx.fillStyle = "rgb(36, 28, 26)";
    ctx.beginPath();
    ctx.ellipse(width * 0.585, height * 0.36, width * 0.072, height * 0.09, 0.12, Math.PI * 0.92, Math.PI * 2.15);
    ctx.fill();

    // Subtle shimmer ripples on ocean
    ctx.fillStyle = "rgba(248, 212, 166, 0.34)";
    for (let i = 0; i < 24; i++) {
      const ry = height * 0.58 + i * 9;
      const rw = Math.max(18, 160 - i * 4.5);
      ctx.fillRect(width * 0.24 - rw * 0.5 + Math.sin(i * 1.7) * 16, ry, rw, 2.2);
    }

    // Build aligned semantic masks
    for (let y = 0; y < mh; y++) {
      const ny = y / mh;
      for (let x = 0; x < mw; x++) {
        const nx = x / mw;
        const i = y * mw + x;
        const headD = Math.hypot((nx - 0.57) / 0.072, (ny - 0.43) / 0.13);
        const torsoD = Math.hypot((nx - 0.57) / 0.17, (ny - 0.88) / 0.36);
        const skin = 1 - smoothstep(0.75, 1.05, headD);
        const subj = Math.max(skin, 1 - smoothstep(0.85, 1.08, torsoD));
        const sky = (1 - smoothstep(0.52, 0.6, ny)) * (1 - subj);
        const fol =
          (1 - smoothstep(0.0, 0.1, Math.abs(ny - 0.54))) *
          (1 - smoothstep(0.28, 0.38, nx)) *
          (1 - subj);
        skinMask[i] = Math.round(skin * 255);
        subjectMask[i] = Math.round(subj * 255);
        skyMask[i] = Math.round(sky * 255);
        foliageMask[i] = Math.round(fol * 255);
        bgMask[i] = Math.round((1 - subj) * 255);
      }
    }
  } else if (spec.id === "sample_urban_arch") {
    // Crisp high-contrast architectural blue sky
    const skyGrad = ctx.createLinearGradient(0, 0, width, height * 0.72);
    skyGrad.addColorStop(0, "rgb(56, 98, 148)");
    skyGrad.addColorStop(0.6, "rgb(122, 158, 194)");
    skyGrad.addColorStop(1, "rgb(208, 218, 228)");
    ctx.fillStyle = skyGrad;
    ctx.fillRect(0, 0, width, height);

    // Warm sunlit concrete facade left
    const facadeL = ctx.createLinearGradient(0, height * 0.14, width * 0.45, height);
    facadeL.addColorStop(0, "rgb(228, 218, 204)");
    facadeL.addColorStop(0.6, "rgb(176, 168, 158)");
    facadeL.addColorStop(1, "rgb(74, 72, 70)");
    ctx.fillStyle = facadeL;
    ctx.beginPath();
    ctx.moveTo(0, height * 0.14);
    ctx.lineTo(width * 0.46, height * 0.28);
    ctx.lineTo(width * 0.46, height);
    ctx.lineTo(0, height);
    ctx.closePath();
    ctx.fill();

    // Cool steel & glass tower right
    const facadeR = ctx.createLinearGradient(width * 0.5, height * 0.08, width, height);
    facadeR.addColorStop(0, "rgb(66, 86, 106)");
    facadeR.addColorStop(0.5, "rgb(38, 52, 68)");
    facadeR.addColorStop(1, "rgb(18, 24, 32)");
    ctx.fillStyle = facadeR;
    ctx.beginPath();
    ctx.moveTo(width * 0.46, height * 0.28);
    ctx.lineTo(width * 0.86, height * 0.08);
    ctx.lineTo(width, height * 0.16);
    ctx.lineTo(width, height);
    ctx.lineTo(width * 0.46, height);
    ctx.closePath();
    ctx.fill();

    // Architectural window grid & warm amber interior reflection
    for (let row = 0; row < 9; row++) {
      for (let col = 0; col < 6; col++) {
        const wx = width * 0.5 + col * 72;
        const wy = height * 0.26 + row * 62 - col * 14;
        ctx.fillStyle = (row + col) % 5 === 0 ? "rgba(236, 176, 108, 0.75)" : "rgba(176, 206, 232, 0.34)";
        ctx.fillRect(wx, wy, 44, 34);
      }
    }

    // Street trees along base
    ctx.fillStyle = "rgb(48, 86, 52)";
    for (let t = 0; t < 5; t++) {
      ctx.beginPath();
      ctx.arc(width * (0.14 + t * 0.18), height * 0.9, 64 + (t % 2) * 18, 0, Math.PI * 2);
      ctx.fill();
    }

    for (let y = 0; y < mh; y++) {
      const ny = y / mh;
      for (let x = 0; x < mw; x++) {
        const nx = x / mw;
        const i = y * mw + x;
        const roofLine = nx < 0.46 ? 0.14 + (nx / 0.46) * 0.14 : 0.28 - ((nx - 0.46) / 0.4) * 0.2;
        const sky = 1 - smoothstep(roofLine - 0.02, roofLine + 0.02, ny);
        const fol = smoothstep(0.78, 0.88, ny);
        const subj = (1 - sky) * (1 - fol * 0.6);
        skyMask[i] = Math.round(sky * 255);
        subjectMask[i] = Math.round(subj * 255);
        foliageMask[i] = Math.round(fol * 255);
        bgMask[i] = Math.round(sky * 255);
      }
    }
  } else {
    // Forest sunbeam: dense foliage, misty shafts, moss floor
    const bgGrad = ctx.createLinearGradient(0, 0, 0, height);
    bgGrad.addColorStop(0, "rgb(142, 168, 148)");
    bgGrad.addColorStop(0.4, "rgb(52, 82, 58)");
    bgGrad.addColorStop(1, "rgb(20, 32, 22)");
    ctx.fillStyle = bgGrad;
    ctx.fillRect(0, 0, width, height);

    // Sunbeams through misty canopy
    const beamGrad = ctx.createRadialGradient(
      width * 0.52,
      height * 0.12,
      12,
      width * 0.52,
      height * 0.28,
      width * 0.58,
    );
    beamGrad.addColorStop(0, "rgba(246, 240, 212, 0.85)");
    beamGrad.addColorStop(0.42, "rgba(182, 206, 174, 0.32)");
    beamGrad.addColorStop(1, "rgba(52, 82, 58, 0)");
    ctx.fillStyle = beamGrad;
    ctx.fillRect(0, 0, width, height);

    // Tree trunks
    const trunks = [0.12, 0.27, 0.72, 0.86];
    for (const tx of trunks) {
      ctx.fillStyle = "rgb(32, 28, 22)";
      ctx.fillRect(width * tx, 0, width * 0.055, height);
    }

    // Layered foliage clusters
    const blobs: [number, number, number, string][] = [
      [0.2, 0.25, 190, "rgba(42, 88, 48, 0.88)"],
      [0.8, 0.22, 210, "rgba(38, 78, 44, 0.88)"],
      [0.14, 0.72, 200, "rgba(56, 108, 54, 0.82)"],
      [0.84, 0.74, 220, "rgba(44, 92, 48, 0.85)"],
      [0.5, 0.82, 250, "rgba(64, 102, 52, 0.72)"],
    ];
    for (const [bx, by, br, col] of blobs) {
      ctx.fillStyle = col;
      ctx.beginPath();
      ctx.arc(width * bx, height * by, br, 0, Math.PI * 2);
      ctx.fill();
    }

    // Center mossy stone path / subject
    const stoneGrad = ctx.createLinearGradient(width * 0.42, height * 0.55, width * 0.62, height);
    stoneGrad.addColorStop(0, "rgb(142, 134, 118)");
    stoneGrad.addColorStop(1, "rgb(66, 62, 54)");
    ctx.fillStyle = stoneGrad;
    ctx.beginPath();
    ctx.moveTo(width * 0.46, height * 0.58);
    ctx.lineTo(width * 0.56, height * 0.58);
    ctx.lineTo(width * 0.68, height);
    ctx.lineTo(width * 0.34, height);
    ctx.closePath();
    ctx.fill();

    for (let y = 0; y < mh; y++) {
      const ny = y / mh;
      for (let x = 0; x < mw; x++) {
        const nx = x / mw;
        const i = y * mw + x;
        const sky = (1 - smoothstep(0.12, 0.34, ny)) * (1 - smoothstep(0.18, 0.38, Math.abs(nx - 0.52)));
        const path = smoothstep(0.55, 0.64, ny) * (1 - smoothstep(0.08, 0.2, Math.abs(nx - 0.51)));
        const fol = Math.max(0, 1 - sky - path * 0.8);
        skyMask[i] = Math.round(sky * 255);
        foliageMask[i] = Math.round(fol * 255);
        subjectMask[i] = Math.round(path * 255);
        bgMask[i] = Math.round((1 - path) * 255);
      }
    }
  }

  // Derive highlights_zone and shadows_zone masks from actual rendered luminance
  const thumbCanvas = document.createElement("canvas");
  thumbCanvas.width = mw;
  thumbCanvas.height = mh;
  const tctx = thumbCanvas.getContext("2d")!;
  tctx.drawImage(canvas, 0, 0, mw, mh);
  const imgData = tctx.getImageData(0, 0, mw, mh).data;

  for (let i = 0; i < mw * mh; i++) {
    const r = imgData[i * 4] / 255;
    const g = imgData[i * 4 + 1] / 255;
    const b = imgData[i * 4 + 2] / 255;
    const y = 0.2126 * r + 0.7152 * g + 0.0722 * b;
    hiMask[i] = Math.round(smoothstep(0.58, 0.86, y) * 255);
    shMask[i] = Math.round((1 - smoothstep(0.12, 0.38, y)) * 255);
  }

  const maskMap: Partial<Record<RegionKind, { width: number; height: number; data: Uint8Array }>> = {
    sky: { width: mw, height: mh, data: skyMask },
    skin: { width: mw, height: mh, data: skinMask },
    subject: { width: mw, height: mh, data: subjectMask },
    foliage: { width: mw, height: mh, data: foliageMask },
    background: { width: mw, height: mh, data: bgMask },
    highlights_zone: { width: mw, height: mh, data: hiMask },
    shadows_zone: { width: mw, height: mh, data: shMask },
  };

  const regions: RegionMeta[] = [];
  const entries: [RegionKind, Uint8Array, number][] = [
    ["sky", skyMask, 0.93],
    ["skin", skinMask, 0.91],
    ["subject", subjectMask, 0.89],
    ["foliage", foliageMask, 0.88],
    ["background", bgMask, 0.86],
    ["highlights_zone", hiMask, 0.95],
    ["shadows_zone", shMask, 0.95],
  ];
  for (const [id, buf, baseConf] of entries) {
    let sum = 0;
    let lumaSum = 0;
    let clipCnt = 0;
    for (let i = 0; i < buf.length; i++) {
      const a = buf[i] / 255;
      if (a > 0.2) {
        sum += a;
        const r = imgData[i * 4] / 255;
        const g = imgData[i * 4 + 1] / 255;
        const b = imgData[i * 4 + 2] / 255;
        lumaSum += (0.2126 * r + 0.7152 * g + 0.0722 * b) * a;
        if (Math.max(r, g, b) >= 0.992) clipCnt += a;
      }
    }
    const areaPct = (sum / buf.length) * 100;
    if (areaPct >= 0.6) {
      regions.push({
        id,
        area_pct: Number(areaPct.toFixed(1)),
        confidence: baseConf,
        mean_luma: Number((lumaSum / Math.max(sum, 1e-4)).toFixed(3)),
        clip_pct: Number(((clipCnt / Math.max(sum, 1e-4)) * 100).toFixed(2)),
        hue_deg: id === "skin" ? 44 : id === "sky" ? 215 : id === "foliage" ? 135 : 0,
        chroma: id === "skin" ? 0.075 : 0.06,
      });
    }
  }

  return {
    spec,
    imageCanvas: canvas,
    thumbDataUrl: thumbCanvas.toDataURL("image/jpeg", 0.86),
    masks: maskMap,
    regions,
  };
}
