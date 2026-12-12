/**
 * Kroma Single-Context WebGL2 Darkroom Engine (`web/src/engine/webgl.ts`)
 *
 * Strictly bit-for-bit aligned with Rust `engine/src/pipeline.rs`, `regions.rs`, and `lut.rs`:
 *   Stage 1  Linearize via hardware `SRGB8_ALPHA8` EOTF prior to bilinear filtering
 *   Stage 2  Geometry (`inv_geometry`: crop, flip, angle, rotate_90)
 *   Stage 3  Mired Bradford WB (ref 5500K, Rec.709 luma-normalized) + Exposure
 *   Stage 4  Global Tone (HL/SH/WH/BL smoothstep) + 0.18-pivot Contrast
 *   Stage 5  Presence (2-stage 2x2 box downsample -> fixed 256px 13-tap Gaussian `GAUSS_13_WEIGHTS`: Dehaze + Clarity)
 *   Stage 6  Tone Curve (256-entry Fritsch-Carlson LUT in sRGB + HDR >1.0 slope extrapolation)
 *   Stage 7  3-Way Color Grading Wheels (ok_hue_unit_rgb Jacobian + balance/blending)
 *   Stage 8  8-Band OKLab HSL (perceptual gamma-2.2 hue + safe_cbrt + constant-L gamut projection)
 *   Stage 9  Global Color (skin-protected OKLab Vibrance + OKLab Saturation)
 *   Stage 10 Local Adjustments (BEFORE 3D LUT! 5-tap cross spatial feathering `offset=feather*0.012` matching regions.rs,
 *            fixed `subIdx` sentinel, radial `feather==0` hard edge, single reused 256px low_rgb)
 *   Stage 11 3D LUT Creative Look (`RGBA16F TEXTURE_3D + GL_NEAREST + texelFetch`, `DOMAIN_MIN/MAX`, 6-simplex tetrahedral interp preserving HDR peak)
 *   Stage 12a Dedicated Bilateral Denoise Passes: separable YCrCb 5/7-tap chroma denoise + 2-pass a-trous luma denoise
 *   Stage 12b Post-Denoise 3x3 Luma Edge-Masked USM + PCG32 `uint` hash virtual 2048px Film Grain
 *   Stage 13 C1 Highlight Roll-off soft shoulder `[0.985, 1.015] -> [0.985, 1.0]`
 *   Stage 14 Gamut Encode (sRGB OETF)
 */

import {
  BUILTIN_LOOKS,
  buildMonotoneCurveLut,
  REGION_KINDS,
  type EditRecipe,
  type RegionKind,
} from "./recipe";
import { buildBuiltinLut3D, type Lut3DData } from "./looks";

const BUILTIN_LOOK_IDS = new Set<string>(BUILTIN_LOOKS.map((l) => l.id));

export interface EngineCapabilities {
  webgl2: boolean;
  colorBufferFloat: boolean;
  textureFloatLinear: boolean;
  degraded: boolean;
  maxTextureSize: number;
  rendererName: string;
}

export interface HistogramTelemetry {
  r: Uint32Array;
  g: Uint32Array;
  b: Uint32Array;
  luma: Uint32Array;
  maxBin: number;
  highlightClipPct: number;
  shadowCrushPct: number;
}

export type SplitMode = "off" | "vertical" | "horizontal";
export type MaskOverlayStyle = 0 | 1 | 2; // 0=ruby, 1=emerald, 2=white contour

export interface DisplayOptions {
  splitMode: SplitMode;
  splitPos: number; // 0..1 screen-normalized coordinate
  splitSwap: boolean;
  showOriginalHold: boolean;
  showZebra: boolean;
  overlayRegion: RegionKind | null;
  overlayStyle: MaskOverlayStyle;
  zoom: number; // 1 = fit, >1 zoomed
  panX: number; // pixel canvas units
  panY: number;
  stageBgRgb: [number, number, number]; // 0..1 neutral stage background
  cropPreviewMode: boolean;
}

interface FboTarget {
  fbo: WebGLFramebuffer;
  tex: WebGLTexture;
  width: number;
  height: number;
  isFloat: boolean;
}

const REGION_TO_INDEX: Record<RegionKind, number> = {
  sky: 0,
  skin: 1,
  subject: 2,
  foliage: 3,
  background: 4,
  highlights_zone: 5,
  shadows_zone: 6,
};

// ============================================================================
// Shared GLSL ES 3.00 Snippets (Strict highp float, highp int, highp sampler3D!)
// ============================================================================

const GLSL_HEADER = `#version 300 es
precision highp float;
precision highp int;
precision highp sampler2D;
precision highp sampler3D;
`;

const FULLSCREEN_VS = `${GLSL_HEADER}
out vec2 v_uv;
void main() {
  vec2 pos = vec2(
    (gl_VertexID == 1) ? 3.0 : -1.0,
    (gl_VertexID == 2) ? 3.0 : -1.0
  );
  v_uv = pos * 0.5 + 0.5;
  gl_Position = vec4(pos, 0.0, 1.0);
}
`;

const GLSL_COMMON = `
const float PI = 3.14159265358979323846;

float luma709(vec3 c) {
  return dot(c, vec3(0.2126, 0.7152, 0.0722));
}

float srgb_eotf_ch(float x) {
  if (x <= 0.0) return 0.0;
  if (x <= 0.04045) return x / 12.92;
  return pow((x + 0.055) / 1.055, 2.4);
}

vec3 srgb_eotf(vec3 c) {
  return vec3(srgb_eotf_ch(c.r), srgb_eotf_ch(c.g), srgb_eotf_ch(c.b));
}

float srgb_oetf_ch(float x) {
  if (x <= 0.0) return 0.0;
  if (x <= 0.0031308) return 12.92 * x;
  return 1.055 * pow(x, 1.0 / 2.4) - 0.055;
}

vec3 srgb_oetf(vec3 c) {
  return vec3(srgb_oetf_ch(c.r), srgb_oetf_ch(c.g), srgb_oetf_ch(c.b));
}

float safe_cbrt(float x) {
  return sign(x) * pow(max(abs(x), 0.0), 1.0 / 3.0);
}

vec3 linear_srgb_to_oklab(vec3 c) {
  float l = 0.4122214708 * c.r + 0.5363325363 * c.g + 0.0514459929 * c.b;
  float m = 0.2119034982 * c.r + 0.6806995451 * c.g + 0.1073969566 * c.b;
  float s = 0.0883024619 * c.r + 0.2817188376 * c.g + 0.6299787005 * c.b;
  float l_ = safe_cbrt(max(l, 0.0));
  float m_ = safe_cbrt(max(m, 0.0));
  float s_ = safe_cbrt(max(s, 0.0));
  return vec3(
    0.2104542553 * l_ + 0.7936177850 * m_ - 0.0040720468 * s_,
    1.9779984951 * l_ - 2.4285922050 * m_ + 0.4505937099 * s_,
    0.0259040371 * l_ + 0.7827717662 * m_ - 0.8086757660 * s_
  );
}

vec3 oklab_to_linear_srgb(vec3 lab) {
  float l_ = lab.x + 0.3963377774 * lab.y + 0.2158037573 * lab.z;
  float m_ = lab.x - 0.1055613458 * lab.y - 0.0638541728 * lab.z;
  float s_ = lab.x - 0.0894841775 * lab.y - 1.2914855480 * lab.z;
  float l = l_ * l_ * l_;
  float m = m_ * m_ * m_;
  float s = s_ * s_ * s_;
  return vec3(
     4.0767416621 * l - 3.3077115913 * m + 0.2309699292 * s,
    -1.2684380046 * l + 2.6097574011 * m - 0.3413193965 * s,
    -0.0041960863 * l - 0.7034186147 * m + 1.7076147010 * s
  );
}

// Constant-L gamut projection matching engine/src/pipeline.rs::oklab_to_linear_rgb_safe
vec3 oklab_to_linear_srgb_safe(vec3 lab) {
  vec3 rgb = oklab_to_linear_srgb(lab);
  float mn = min(rgb.r, min(rgb.g, rgb.b));
  if (mn < 0.0) {
    float y = max(lab.x * lab.x * lab.x, 0.0);
    float t = clamp(y / max(y - mn, 1e-6), 0.0, 1.0);
    rgb = vec3(y) + (rgb - vec3(y)) * t;
  }
  return max(rgb, vec3(0.0));
}

// Perceptual gamma-2.2 hue [0..360), HSV saturation [0..1], and normalized max component
vec3 linear_rgb_to_perceptual_hs(vec3 c) {
  float peak = max(max(c.r, c.g), max(c.b, 1.0));
  float inv_g = 1.0 / 2.2;
  vec3 p = pow(max(c, vec3(0.0)) / peak, vec3(inv_g));
  float cmax = max(p.r, max(p.g, p.b));
  float cmin = min(p.r, min(p.g, p.b));
  float delta = cmax - cmin;
  if (delta < 1e-5 || cmax < 1e-5) {
    return vec3(0.0, 0.0, cmax);
  }
  float sat = delta / cmax;
  float h_raw;
  if (abs(cmax - p.r) < 1e-6) {
    h_raw = mod((p.g - p.b) / delta + 6.0, 6.0);
  } else if (abs(cmax - p.g) < 1e-6) {
    h_raw = (p.b - p.r) / delta + 2.0;
  } else {
    h_raw = (p.r - p.g) / delta + 4.0;
  }
  return vec3(mod(h_raw * 60.0 + 360.0, 360.0), sat, cmax);
}

vec2 inv_geometry(
  vec2 uv_out,
  vec4 crop_rect,
  float angle_rad,
  int rot90,
  vec2 flip_hv,
  float src_aspect
) {
  vec2 uv = crop_rect.xy + uv_out * crop_rect.zw;
  if (flip_hv.x > 0.5) uv.x = 1.0 - uv.x;
  if (flip_hv.y > 0.5) uv.y = 1.0 - uv.y;
  float rotated_aspect = (rot90 == 90 || rot90 == 270) ? (1.0 / max(src_aspect, 1e-4)) : src_aspect;
  if (abs(angle_rad) > 1e-5) {
    vec2 d = uv - vec2(0.5);
    d.x *= rotated_aspect;
    float c = cos(-angle_rad);
    float s = sin(-angle_rad);
    vec2 r = vec2(d.x * c - d.y * s, d.x * s + d.y * c);
    r.x /= rotated_aspect;
    uv = r + vec2(0.5);
  }
  if (rot90 == 90) {
    uv = vec2(uv.y, 1.0 - uv.x);
  } else if (rot90 == 180) {
    uv = vec2(1.0 - uv.x, 1.0 - uv.y);
  } else if (rot90 == 270) {
    uv = vec2(1.0 - uv.y, uv.x);
  }
  return uv;
}

vec3 wb_gains(float temp_k, float tint_v) {
  float warm = clamp((1e6 / 5500.0 - 1e6 / max(temp_k, 1500.0)) / 140.0, -1.35, 1.35);
  float tn = clamp(tint_v / 150.0, -1.0, 1.0);
  vec3 g_raw = vec3(
    exp2(warm * 0.52 + tn * 0.22),
    exp2(-tn * 0.34),
    exp2(-warm * 0.58 + tn * 0.22)
  );
  return g_raw / max(luma709(g_raw), 1e-4);
}

vec3 local_wb_gains(float temp_norm, float tint_norm) {
  if (abs(temp_norm) < 1e-4 && abs(tint_norm) < 1e-4) {
    return vec3(1.0);
  }
  float warm = temp_norm * 0.65;
  float tn = tint_norm * 0.65;
  vec3 g_raw = vec3(
    exp2(warm * 0.52 + tn * 0.22),
    exp2(-tn * 0.34),
    exp2(-warm * 0.58 + tn * 0.22)
  );
  return g_raw / max(luma709(g_raw), 1e-4);
}
`;

// ---- Pass 1: Stages 1 (SRGB8_ALPHA8 hardware EOTF), 2, 3, 4 ----
const PASS1_FS = `${GLSL_HEADER}
${GLSL_COMMON}

uniform sampler2D u_source; // SRGB8_ALPHA8 -> hardware linearize BEFORE bilinear filtering!
uniform vec4 u_crop;
uniform float u_angle_rad;
uniform int u_rot90;
uniform vec2 u_flip_hv;
uniform float u_src_aspect;

uniform float u_temp;
uniform float u_tint;
uniform float u_exposure;

uniform float u_contrast;
uniform float u_highlights;
uniform float u_shadows;
uniform float u_whites;
uniform float u_blacks;

in vec2 v_uv;
out vec4 fragColor;

void main() {
  vec2 uv_out = vec2(v_uv.x, 1.0 - v_uv.y);
  vec2 uv_src = inv_geometry(uv_out, u_crop, u_angle_rad, u_rot90, u_flip_hv, u_src_aspect);

  if (uv_src.x < 0.0 || uv_src.x > 1.0 || uv_src.y < 0.0 || uv_src.y > 1.0) {
    fragColor = vec4(0.0, 0.0, 0.0, 1.0);
    return;
  }

  // Stage 1: Hardware SRGB8_ALPHA8 linear fetch (no duplicate srgb_eotf!)
  vec3 c = max(texture(u_source, uv_src).rgb, vec3(0.0));

  // Stage 3: WB + Exposure
  vec3 g = wb_gains(u_temp, u_tint);
  c = c * g * exp2(u_exposure);

  // Stage 4: Global Tone
  float y = max(luma709(c), 0.0);
  float p = pow(clamp(y, 0.0, 2.0), 0.45);
  float hl_w = smoothstep(0.45, 0.92, p);
  float sh_w = 1.0 - smoothstep(0.08, 0.55, p);
  float wh_w = smoothstep(0.72, 1.0, p);
  float bl_w = 1.0 - smoothstep(0.0, 0.28, p);
  float ev_adj =
    (u_highlights / 100.0) * 0.85 * hl_w +
    (u_shadows / 100.0) * 0.95 * sh_w +
    (u_whites / 100.0) * 0.55 * wh_w +
    (u_blacks / 100.0) * 0.45 * bl_w;
  c = c * exp2(ev_adj);

  if (abs(u_contrast) > 1e-4) {
    float k = 1.0 + (u_contrast / 100.0) * 0.55;
    c = 0.18 * pow(max(c / 0.18, vec3(0.0)), vec3(k));
  }

  fragColor = vec4(max(c, vec3(0.0)), 1.0);
}
`;

// ---- Exact Integer-Bin Area-Average 256px Pyramid Resample (matches pipeline.rs:475-516) ----
const PYRAMID_RESAMPLE_FS = `${GLSL_HEADER}
uniform sampler2D u_tex;
uniform ivec2 u_src_dim;
uniform ivec2 u_dst_dim;
in vec2 v_uv;
out vec4 fragColor;

void main() {
  if (u_src_dim.x >= u_dst_dim.x && u_src_dim.y >= u_dst_dim.y) {
    ivec2 out_px = clamp(ivec2(gl_FragCoord.xy), ivec2(0), u_dst_dim - ivec2(1));
    int px = out_px.x;
    int py = (u_dst_dim.y - 1) - out_px.y;

    int x0 = (px * u_src_dim.x) / u_dst_dim.x;
    int x1 = min(u_src_dim.x, max(x0 + 1, ((px + 1) * u_src_dim.x) / u_dst_dim.x));
    int y0 = (py * u_src_dim.y) / u_dst_dim.y;
    int y1 = min(u_src_dim.y, max(y0 + 1, ((py + 1) * u_src_dim.y) / u_dst_dim.y));

    vec3 acc = vec3(0.0);
    float cnt = 0.0;
    for (int sy = y0; sy < y1; sy++) {
      int src_y_gl = (u_src_dim.y - 1) - sy;
      for (int sx = x0; sx < x1; sx++) {
        acc += texelFetch(u_tex, ivec2(sx, src_y_gl), 0).rgb;
        cnt += 1.0;
      }
    }
    fragColor = vec4(acc / max(cnt, 1.0), 1.0);
  } else {
    fragColor = vec4(max(texture(u_tex, v_uv).rgb, vec3(0.0)), 1.0);
  }
}
`;

// ---- Pass 2: Fixed 256px Exact Normalized 13-tap Separable Gaussian Blur (GAUSS_13_WEIGHTS) ----
const BLUR_FS = `${GLSL_HEADER}
uniform sampler2D u_tex;
uniform ivec2 u_dim;
uniform ivec2 u_step;
in vec2 v_uv;
out vec4 fragColor;

void main() {
  const float weights[7] = float[7](
    0.12164134, 0.11677308, 0.10329467, 0.08420108,
    0.06323653, 0.04376556, 0.02790841
  );
  ivec2 max_c = max(u_dim - ivec2(1), ivec2(0));
  ivec2 p = clamp(ivec2(gl_FragCoord.xy), ivec2(0), max_c);
  vec3 sum = texelFetch(u_tex, p, 0).rgb * weights[0];
  for (int i = 1; i < 7; i++) {
    ivec2 off = u_step * i;
    float w = weights[i];
    vec3 a = texelFetch(u_tex, clamp(p + off, ivec2(0), max_c), 0).rgb;
    vec3 b = texelFetch(u_tex, clamp(p - off, ivec2(0), max_c), 0).rgb;
    sum += (a + b) * w;
  }
  fragColor = vec4(sum, 1.0);
}
`;

// ---- Pass 3: Stages 5, 6, 7, 8, 9 ----
const PASS3_MID_FS = `${GLSL_HEADER}
${GLSL_COMMON}

uniform sampler2D u_tex;
uniform sampler2D u_low_tex;
uniform sampler2D u_curve_tex;

uniform float u_dehaze;
uniform float u_clarity;
uniform int u_has_curve;

uniform vec3 u_cg_sh;
uniform vec3 u_cg_mid;
uniform vec3 u_cg_hi;
uniform float u_cg_balance;
uniform float u_cg_blending;

uniform vec3 u_hsl[8];
uniform int u_has_hsl;

uniform float u_vibrance;
uniform float u_saturation;

in vec2 v_uv;
out vec4 fragColor;

float eval_curve_channel(float u, int ch) {
  if (u <= 0.0) {
    return texelFetch(u_curve_tex, ivec2(0, 0), 0)[ch];
  }
  if (u <= 1.0) {
    float fidx = u * 255.0;
    int i0 = int(floor(fidx));
    int i1 = min(i0 + 1, 255);
    float frac = fidx - float(i0);
    float v0 = texelFetch(u_curve_tex, ivec2(i0, 0), 0)[ch];
    float v1 = texelFetch(u_curve_tex, ivec2(i1, 0), 0)[ch];
    return mix(v0, v1, frac);
  }
  float y255 = texelFetch(u_curve_tex, ivec2(255, 0), 0)[ch];
  float y251 = texelFetch(u_curve_tex, ivec2(251, 0), 0)[ch];
  float slope = (y255 - y251) / (4.0 / 255.0);
  return max(y255 + slope * (u - 1.0), 0.0);
}

vec3 ok_hue_unit_rgb(float hue_deg) {
  float rad = radians(hue_deg);
  float a = cos(rad);
  float b = sin(rad);
  float dl = 0.39633778 * a + 0.21580376 * b;
  float dm = -0.10556135 * a - 0.06385417 * b;
  float ds = -0.08948418 * a - 1.29148555 * b;
  vec3 tr = vec3(
     4.07674166 * dl - 3.30771159 * dm + 0.23096993 * ds,
    -1.26843800 * dl + 2.60975740 * dm - 0.34131940 * ds,
    -0.00419609 * dl - 0.70341861 * dm + 1.70761470 * ds
  );
  vec3 z = tr - vec3(luma709(tr));
  return z / max(length(z), 1e-5);
}

void main() {
  vec3 c = texture(u_tex, v_uv).rgb;

  // Stage 5: Presence
  if (abs(u_dehaze) > 1e-4 || abs(u_clarity) > 1e-4) {
    vec3 low_rgb = texture(u_low_tex, v_uv).rgb;
    if (abs(u_dehaze) > 1e-4) {
      float d = u_dehaze / 100.0;
      float m_low = max(min(low_rgb.r, min(low_rgb.g, low_rgb.b)), 0.0);
      float veil = clamp(m_low * 0.85, 0.0, 0.65);
      float t = max(1.0 - d * veil * 0.72, 0.35);
      float shift = veil * d * 0.42;
      c = max((c - vec3(shift)) / t, vec3(0.0));
      low_rgb = max((low_rgb - vec3(shift)) / t, vec3(0.0));
      vec3 lab = linear_srgb_to_oklab(c);
      float cs = max(1.0 + d * 0.14, 0.0);
      lab.yz *= cs;
      c = oklab_to_linear_srgb_safe(lab);
    }
    if (abs(u_clarity) > 1e-4) {
      float cl = u_clarity / 100.0;
      float lc = max(luma709(c), 0.0);
      float ll = max(luma709(low_rgb), 0.0);
      float lp = clamp(pow(lc, 0.45), 0.0, 1.0);
      float mid_w = 4.0 * lp * (1.0 - lp);
      float detail_l = lc - ll;
      float gain = max(1.0 + cl * 0.55 * mid_w * clamp(detail_l / max(lc, 0.04), -0.8, 0.8), 0.0);
      c *= gain;
    }
  }

  // Stage 6: Tone Curve
  if (u_has_curve != 0) {
    vec3 u = srgb_oetf(max(c, vec3(0.0)));
    u.r = eval_curve_channel(eval_curve_channel(u.r, 0), 1);
    u.g = eval_curve_channel(eval_curve_channel(u.g, 0), 2);
    u.b = eval_curve_channel(eval_curve_channel(u.b, 0), 3);
    c = srgb_eotf(max(u, vec3(0.0)));
  }

  // Stage 7: 3-Way Color Grading Wheels
  if (
    u_cg_sh.y > 1e-4 || abs(u_cg_sh.z) > 1e-4 ||
    u_cg_mid.y > 1e-4 || abs(u_cg_mid.z) > 1e-4 ||
    u_cg_hi.y > 1e-4 || abs(u_cg_hi.z) > 1e-4
  ) {
    float y = max(luma709(c), 0.0);
    float p = clamp(pow(y, 0.45), 0.0, 1.0);
    float bal = (u_cg_balance / 100.0) * 0.25;
    float bw = 0.18 + (u_cg_blending / 100.0) * 0.32;
    float w_sh = 1.0 - smoothstep(0.15 + bal - bw * 0.5, 0.50 + bal + bw * 0.5, p);
    float w_hi = smoothstep(0.50 + bal - bw * 0.5, 0.85 + bal + bw * 0.5, p);
    float w_mid = clamp(1.0 - w_sh - w_hi, 0.0, 1.0);

    vec3 tint_sh = u_cg_sh.y > 1e-4 ? ok_hue_unit_rgb(u_cg_sh.x) * (u_cg_sh.y / 100.0) * 0.22 : vec3(0.0);
    vec3 tint_mid = u_cg_mid.y > 1e-4 ? ok_hue_unit_rgb(u_cg_mid.x) * (u_cg_mid.y / 100.0) * 0.22 : vec3(0.0);
    vec3 tint_hi = u_cg_hi.y > 1e-4 ? ok_hue_unit_rgb(u_cg_hi.x) * (u_cg_hi.y / 100.0) * 0.22 : vec3(0.0);

    float amp = min(y * 0.70 + 0.06, 1.5);
    vec3 tint_sum = (tint_sh * w_sh + tint_mid * w_mid + tint_hi * w_hi) * amp;
    float l_ev =
      w_sh * (u_cg_sh.z / 100.0) * 0.35 +
      w_mid * (u_cg_mid.z / 100.0) * 0.35 +
      w_hi * (u_cg_hi.z / 100.0) * 0.35;
    c = max((c + tint_sum) * exp2(l_ev), vec3(0.0));
  }

  // Stage 8: 8-Band OKLab HSL
  if (u_has_hsl != 0) {
    vec3 hs = linear_rgb_to_perceptual_hs(c);
    float chroma_gate = smoothstep(0.02, 0.10, hs.y) * smoothstep(0.005, 0.03, hs.z);
    if (chroma_gate >= 1e-4) {
      const float centers[8] = float[8](0.0, 30.0, 60.0, 120.0, 180.0, 240.0, 280.0, 320.0);
      float hue_deg = hs.x;
      int i0 = 0;
      int i1 = 1;
      float t = 0.0;
      if (hue_deg >= 320.0) {
        i0 = 7;
        i1 = 0;
        t = (hue_deg - 320.0) / 40.0;
      } else {
        for (int s_idx = 0; s_idx < 7; s_idx++) {
          if (hue_deg >= centers[s_idx + 1]) {
            i0 = s_idx + 1;
          }
        }
        i1 = i0 + 1;
        t = (hue_deg - centers[i0]) / max(centers[i1] - centers[i0], 1.0);
      }
      float s_w = smoothstep(0.0, 1.0, t);
      vec3 d_hsl = mix(u_hsl[i0], u_hsl[i1], s_w) / 100.0;
      if (abs(d_hsl.x) >= 1e-4 || abs(d_hsl.y) >= 1e-4 || abs(d_hsl.z) >= 1e-4) {
        vec3 lab = linear_srgb_to_oklab(max(c, vec3(0.0)));
        if (abs(d_hsl.z) >= 1e-4) {
          lab.x = max(lab.x * exp2(d_hsl.z * 0.28 * chroma_gate), 0.0);
        }
        if (abs(d_hsl.x) >= 1e-4) {
          float theta = d_hsl.x * (PI / 6.0) * chroma_gate;
          float ct = cos(theta);
          float st = sin(theta);
          lab.yz = vec2(lab.y * ct - lab.z * st, lab.y * st + lab.z * ct);
        }
        if (abs(d_hsl.y) >= 1e-4) {
          float sat_scale = clamp(1.0 + d_hsl.y * chroma_gate, 0.0, 2.0);
          lab.yz *= sat_scale;
        }
        c = oklab_to_linear_srgb_safe(lab);
      }
    }
  }

  // Stage 9: Global Color
  if (abs(u_vibrance) > 1e-4 || abs(u_saturation) > 1e-4) {
    float vib = u_vibrance / 100.0;
    float sat = u_saturation / 100.0;
    vec3 lab = linear_srgb_to_oklab(max(c, vec3(0.0)));
    float chroma = length(lab.yz);
    float hue = atan(lab.z, lab.y);
    float hue_diff = abs(hue - 0.88);
    float skin_w = (1.0 - smoothstep(0.0, 0.48, hue_diff))
      * smoothstep(0.02, 0.06, chroma)
      * (1.0 - smoothstep(0.14, 0.24, chroma));
    float vib_term = vib >= 0.0
      ? vib * (1.0 - smoothstep(0.04, 0.22, chroma)) * (1.0 - 0.55 * skin_w)
      : vib * (1.0 - 0.35 * skin_w);
    float sat_scale = clamp((1.0 + sat) * (1.0 + vib_term * 0.72), 0.0, 2.8);
    lab.yz *= sat_scale;
    c = oklab_to_linear_srgb_safe(lab);
  }

  fragColor = vec4(max(c, vec3(0.0)), 1.0);
}
`;

// ---- Pass 4: Stage 10 Local Adjustments (5-tap spatial feather + fixed subIdx) + Stage 11 3D LUT ----
const PASS4_LOCAL_LUT_FS = `${GLSL_HEADER}
${GLSL_COMMON}

uniform sampler2D u_tex;
uniform sampler2D u_low_tex;
uniform sampler3D u_lut_tex;
uniform sampler2D u_mask_0;
uniform sampler2D u_mask_1;
uniform sampler2D u_mask_2;
uniform sampler2D u_mask_3;
uniform sampler2D u_mask_4;
uniform sampler2D u_mask_5;
uniform sampler2D u_mask_6;
uniform int u_mask_present[7];

uniform vec4 u_crop;
uniform float u_angle_rad;
uniform int u_rot90;
uniform vec2 u_flip_hv;
uniform float u_src_aspect;
uniform float u_out_aspect;

uniform int u_local_count;
uniform vec4 u_loc_meta[8];
uniform vec4 u_loc_paramA[8];
uniform vec4 u_loc_paramB[8];
uniform vec4 u_loc_adjA[8];
uniform vec4 u_loc_adjB[8];

uniform int u_lut_active;
uniform int u_lut_size;
uniform float u_lut_strength;
uniform vec3 u_lut_domain_min;
uniform vec3 u_lut_domain_max;

in vec2 v_uv;
out vec4 fragColor;

float sample_region_mask_raw(int idx, vec2 uv_src) {
  if (idx == 0) return texture(u_mask_0, uv_src).r;
  if (idx == 1) return texture(u_mask_1, uv_src).r;
  if (idx == 2) return texture(u_mask_2, uv_src).r;
  if (idx == 3) return texture(u_mask_3, uv_src).r;
  if (idx == 4) return texture(u_mask_4, uv_src).r;
  if (idx == 5) return texture(u_mask_5, uv_src).r;
  return texture(u_mask_6, uv_src).r;
}

// Exact 5-tap cross spatial feathering matching engine/src/regions.rs::sample_feathered
float sample_region_mask_feathered(int idx, vec2 uv_src, float feather) {
  if (idx < 0 || idx > 6 || u_mask_present[idx] == 0) return 0.0;
  if (uv_src.x < 0.0 || uv_src.x > 1.0 || uv_src.y < 0.0 || uv_src.y > 1.0) return 0.0;
  float f = clamp(feather, 0.0, 1.0);
  float center = sample_region_mask_raw(idx, uv_src);
  if (f < 1e-4) return center;
  float d = f * 0.012;
  float l  = sample_region_mask_raw(idx, vec2(clamp(uv_src.x - d, 0.0, 1.0), uv_src.y));
  float r  = sample_region_mask_raw(idx, vec2(clamp(uv_src.x + d, 0.0, 1.0), uv_src.y));
  float up = sample_region_mask_raw(idx, vec2(uv_src.x, clamp(uv_src.y - d, 0.0, 1.0)));
  float dn = sample_region_mask_raw(idx, vec2(uv_src.x, clamp(uv_src.y + d, 0.0, 1.0)));
  return (center * 2.0 + l + r + up + dn) * (1.0 / 6.0);
}

float hue_dist(float a, float b) {
  float d = abs(a - b);
  return min(d, 360.0 - d);
}

// Exact 6-simplex Tetrahedral Interpolation with DOMAIN_MIN/MAX normalization matching lut.rs
vec3 eval_lut_tetrahedral(vec3 srgb_in, int N) {
  vec3 span = max(u_lut_domain_max - u_lut_domain_min, vec3(1e-6));
  vec3 norm_in = clamp((srgb_in - u_lut_domain_min) / span, 0.0, 1.0);
  float maxIdx = float(N - 1);
  vec3 scaled = norm_in * maxIdx;
  ivec3 i0 = ivec3(floor(scaled));
  ivec3 i1 = min(i0 + ivec3(1), ivec3(N - 1));
  vec3 f = scaled - vec3(i0);

  vec3 c000 = texelFetch(u_lut_tex, i0, 0).rgb;
  vec3 c111 = texelFetch(u_lut_tex, i1, 0).rgb;

  if (f.r >= f.g) {
    if (f.g >= f.b) {
      vec3 c100 = texelFetch(u_lut_tex, ivec3(i1.r, i0.g, i0.b), 0).rgb;
      vec3 c110 = texelFetch(u_lut_tex, ivec3(i1.r, i1.g, i0.b), 0).rgb;
      return c000 + (c100 - c000) * f.r + (c110 - c100) * f.g + (c111 - c110) * f.b;
    } else if (f.r >= f.b) {
      vec3 c100 = texelFetch(u_lut_tex, ivec3(i1.r, i0.g, i0.b), 0).rgb;
      vec3 c101 = texelFetch(u_lut_tex, ivec3(i1.r, i0.g, i1.b), 0).rgb;
      return c000 + (c100 - c000) * f.r + (c111 - c101) * f.g + (c101 - c100) * f.b;
    } else {
      vec3 c001 = texelFetch(u_lut_tex, ivec3(i0.r, i0.g, i1.b), 0).rgb;
      vec3 c101 = texelFetch(u_lut_tex, ivec3(i1.r, i0.g, i1.b), 0).rgb;
      return c000 + (c101 - c001) * f.r + (c111 - c101) * f.g + (c001 - c000) * f.b;
    }
  } else {
    if (f.b >= f.g) {
      vec3 c001 = texelFetch(u_lut_tex, ivec3(i0.r, i0.g, i1.b), 0).rgb;
      vec3 c011 = texelFetch(u_lut_tex, ivec3(i0.r, i1.g, i1.b), 0).rgb;
      return c000 + (c111 - c011) * f.r + (c011 - c001) * f.g + (c001 - c000) * f.b;
    } else if (f.b >= f.r) {
      vec3 c010 = texelFetch(u_lut_tex, ivec3(i0.r, i1.g, i0.b), 0).rgb;
      vec3 c011 = texelFetch(u_lut_tex, ivec3(i0.r, i1.g, i1.b), 0).rgb;
      return c000 + (c111 - c011) * f.r + (c010 - c000) * f.g + (c011 - c010) * f.b;
    } else {
      vec3 c010 = texelFetch(u_lut_tex, ivec3(i0.r, i1.g, i0.b), 0).rgb;
      vec3 c110 = texelFetch(u_lut_tex, ivec3(i1.r, i1.g, i0.b), 0).rgb;
      return c000 + (c110 - c010) * f.r + (c010 - c000) * f.g + (c111 - c110) * f.b;
    }
  }
}

void main() {
  vec3 c = texture(u_tex, v_uv).rgb;
  vec2 uv_out = vec2(v_uv.x, 1.0 - v_uv.y);

  // Stage 10: Local Adjustments (strictly BEFORE Stage 11 3D LUT)
  if (u_local_count > 0) {
    vec2 uv_src = inv_geometry(uv_out, u_crop, u_angle_rad, u_rot90, u_flip_hv, u_src_aspect);
    bool geom_in_bounds = (uv_src.x >= 0.0 && uv_src.x <= 1.0 && uv_src.y >= 0.0 && uv_src.y <= 1.0);
    vec3 low_rgb = texture(u_low_tex, v_uv).rgb;

    for (int i = 0; i < 8; i++) {
      if (i >= u_local_count) break;
      if (!geom_in_bounds) break;
      vec4 meta = u_loc_meta[i];
      int kind = int(meta.x + 0.5);
      float opacity = meta.y;
      bool invert = meta.z > 0.5;
      float feather = meta.w;
      vec4 pA = u_loc_paramA[i];
      vec4 pB = u_loc_paramB[i];

      float alpha = 0.0;
      if (kind == 0) {
        int regIdx = int(pA.x + 0.5);
        if (regIdx < 0 || regIdx > 6 || u_mask_present[regIdx] == 0) {
          continue;
        }
        // Critical fix: negative sentinel -1.0 must stay -1, never round to 0 (sky)!
        int subIdx = pA.y < -0.5 ? -1 : int(pA.y + 0.5);
        float a1 = sample_region_mask_feathered(regIdx, uv_src, feather);
        float a2 = subIdx >= 0 ? sample_region_mask_feathered(subIdx, uv_src, feather) : 0.0;
        alpha = clamp(a1 - a2, 0.0, 1.0);
      } else if (kind == 1) {
        vec2 d = uv_out - pA.xy;
        d.x *= u_out_aspect;
        float cr = cos(-pB.x);
        float sr = sin(-pB.x);
        vec2 rot = vec2(d.x * cr - d.y * sr, d.x * sr + d.y * cr);
        float rx_norm = max(pA.z, 0.01);
        float ry_norm = max(pA.w, 0.01);
        vec2 rad = vec2(rx_norm * u_out_aspect, ry_norm);
        float dist = length(rot / rad);
        float inner = clamp(1.0 - feather / 100.0, 0.0, 0.99);
        alpha = 1.0 - smoothstep(inner, 1.0, dist);
      } else if (kind == 2) {
        vec2 p0 = vec2(pA.x * u_out_aspect, pA.y);
        vec2 p1 = vec2(pA.z * u_out_aspect, pA.w);
        vec2 cur = vec2(uv_out.x * u_out_aspect, uv_out.y);
        vec2 dir = p1 - p0;
        float len2 = max(dot(dir, dir), 1e-6);
        float proj = dot(cur - p0, dir) / len2;
        alpha = 1.0 - smoothstep(0.0, 1.0, proj);
      } else if (kind == 3) {
        float lp = pow(clamp(luma709(c), 0.0, 1.0), 0.45);
        float lo = pA.x <= 0.001 ? 1.0 : smoothstep(max(pA.x - feather, 0.0), pA.x + 1e-4, lp);
        float hi = pA.y >= 0.999 ? 1.0 : (1.0 - smoothstep(pA.y - 1e-4, min(pA.y + feather, 1.0), lp));
        alpha = clamp(lo * hi, 0.0, 1.0);
      } else if (kind == 4) {
        vec3 hs = linear_rgb_to_perceptual_hs(c);
        float d_hue = hue_dist(hs.x, pA.x);
        float hw = pA.y;
        float inner_w = hw * (1.0 - feather);
        float outer_w = hw * (1.0 + feather * 0.5) + 1.0;
        float w_hue = 1.0 - smoothstep(inner_w, outer_w, d_hue);
        float w_sat = smoothstep(max(pA.z - 0.06, 0.0), pA.z + 0.04, hs.y);
        alpha = w_hue * w_sat;
      }

      if (invert) alpha = 1.0 - alpha;
      alpha = clamp(alpha * opacity, 0.0, 1.0);

      if (alpha > 1e-4) {
        vec4 adjA = u_loc_adjA[i];
        vec4 adjB = u_loc_adjB[i];
        float exp_gain = exp2(adjA.x);
        vec3 lc = c * local_wb_gains(adjB.x / 100.0, adjB.y / 100.0) * exp_gain;

        if (abs(adjA.z) > 1e-4 || abs(adjA.w) > 1e-4) {
          float ly = max(luma709(lc), 0.0);
          float lp = pow(clamp(ly, 0.0, 2.0), 0.45);
          float hlw = smoothstep(0.45, 0.92, lp);
          float shw = 1.0 - smoothstep(0.08, 0.55, lp);
          float ev = (adjA.z / 100.0) * 0.85 * hlw + (adjA.w / 100.0) * 0.95 * shw;
          lc *= exp2(ev);
        }
        if (abs(adjA.y) > 1e-4) {
          float k = 1.0 + (adjA.y / 100.0) * 0.55;
          lc = 0.18 * pow(max(lc / 0.18, vec3(0.0)), vec3(k));
        }
        if (abs(adjB.w) > 1e-4) {
          float lcl = adjB.w / 100.0;
          float ly = max(luma709(lc), 0.0);
          float ll = max(luma709(low_rgb), 0.0) * exp_gain;
          float lp = clamp(pow(ly, 0.45), 0.0, 1.0);
          float mw = 4.0 * lp * (1.0 - lp);
          float dl = ly - ll;
          lc *= max(1.0 + lcl * 0.55 * mw * clamp(dl / max(ly, 0.04), -0.8, 0.8), 0.0);
        }
        if (abs(adjB.z) > 1e-4) {
          vec3 lab = linear_srgb_to_oklab(max(lc, vec3(0.0)));
          float s_scale = clamp(1.0 + adjB.z / 100.0, 0.0, 2.5);
          lab.yz *= s_scale;
          lc = oklab_to_linear_srgb_safe(lab);
        }

        c = mix(c, max(lc, vec3(0.0)), alpha);
      }
    }
  }

  // Stage 11: 3D LUT Creative Look
  if (u_lut_active != 0 && u_lut_strength > 1e-4 && u_lut_size >= 2) {
    float peak = max(max(c.r, c.g), max(c.b, 1.0));
    vec3 c_norm = clamp(c / peak, 0.0, 1.0);
    vec3 s_in = srgb_oetf(c_norm);
    vec3 s_out = eval_lut_tetrahedral(s_in, u_lut_size);
    vec3 lut_lin = srgb_eotf(max(s_out, vec3(0.0))) * peak;
    c = mix(c, lut_lin, clamp(u_lut_strength / 100.0, 0.0, 1.0));
  }

  fragColor = vec4(max(c, vec3(0.0)), 1.0);
}
`;

// ---- Stage 12a-1: Separable YCrCb Perceptual Bilateral Chroma Denoise (r=3, sqrt(Y) guide) ----
const CHROMA_DENOISE_H_FS = `${GLSL_HEADER}
${GLSL_COMMON}

uniform sampler2D u_tex;
uniform vec2 u_texel_size;
uniform float u_strength;

in vec2 v_uv;
out vec4 fragColor;

void main() {
  const float SW[4] = float[4](1.0, 0.85, 0.60, 0.35);
  vec3 c = texture(u_tex, v_uv).rgb;
  float yc = max(luma709(c), 0.0);
  float pc = sqrt(yc);
  float sigma_p = 0.045 + 0.140 * u_strength;
  float inv_2s2 = 1.0 / (2.0 * sigma_p * sigma_p);

  float wsum = 0.0;
  float cr_acc = 0.0;
  float cb_acc = 0.0;
  for (int dx = -3; dx <= 3; dx++) {
    vec2 uv = clamp(v_uv + vec2(float(dx) * u_texel_size.x, 0.0), vec2(0.0), vec2(1.0));
    vec3 sc = texture(u_tex, uv).rgb;
    float sy = max(luma709(sc), 0.0);
    float ps = sqrt(sy);
    float dp = ps - pc;
    float sw = SW[abs(dx)];
    float w = sw * exp(-dp * dp * inv_2s2);
    wsum += w;
    cr_acc += (sc.r - sy) * w;
    cb_acc += (sc.b - sy) * w;
  }
  float inv = 1.0 / max(wsum, 1e-6);
  fragColor = vec4(pc, cr_acc * inv, cb_acc * inv, 1.0);
}
`;

const CHROMA_DENOISE_V_FS = `${GLSL_HEADER}
${GLSL_COMMON}

uniform sampler2D u_orig;
uniform sampler2D u_tmp; // (pc, cr_tmp, cb_tmp)
uniform vec2 u_texel_size;
uniform float u_strength;

in vec2 v_uv;
out vec4 fragColor;

void main() {
  const float SW[4] = float[4](1.0, 0.85, 0.60, 0.35);
  vec3 orig = texture(u_orig, v_uv).rgb;
  float yc = max(luma709(orig), 0.0);
  float pc = sqrt(yc);
  float cr_orig = orig.r - yc;
  float cb_orig = orig.b - yc;

  float sigma_p = 0.045 + 0.140 * u_strength;
  float inv_2s2 = 1.0 / (2.0 * sigma_p * sigma_p);

  float wsum = 0.0;
  float cr_acc = 0.0;
  float cb_acc = 0.0;
  for (int dy_i = -3; dy_i <= 3; dy_i++) {
    vec2 uv = clamp(v_uv + vec2(0.0, float(dy_i) * u_texel_size.y), vec2(0.0), vec2(1.0));
    vec3 t = texture(u_tmp, uv).rgb;
    float dp = t.x - pc;
    float sw = SW[abs(dy_i)];
    float w = sw * exp(-dp * dp * inv_2s2);
    wsum += w;
    cr_acc += t.y * w;
    cb_acc += t.z * w;
  }
  float inv = 1.0 / max(wsum, 1e-6);
  float cr_f = mix(cr_orig, cr_acc * inv, u_strength);
  float cb_f = mix(cb_orig, cb_acc * inv, u_strength);
  float r = max(yc + cr_f, 0.0);
  float b = max(yc + cb_f, 0.0);
  float g = max((yc - 0.2126 * r - 0.0722 * b) / 0.7152, 0.0);
  fragColor = vec4(r, g, b, 1.0);
}
`;

// ---- Stage 12a-2: 3-Pass A-Trous (step = 1, 2, 4) Perceptual Bilateral Luma Denoise ----
const LUMA_DENOISE_INIT_FS = `${GLSL_HEADER}
${GLSL_COMMON}

uniform sampler2D u_tex;
uniform vec2 u_texel_size;
uniform float u_strength;

in vec2 v_uv;
out vec4 fragColor;

void main() {
  vec3 c = texture(u_tex, v_uv).rgb;
  float pc = sqrt(max(luma709(c), 0.0));
  float sigma = 0.024 + 0.092 * u_strength;
  float inv_2s2 = 1.0 / max(2.0 * sigma * sigma, 1e-7);

  float wsum = 0.0;
  float acc = 0.0;
  for (int oy = -1; oy <= 1; oy++) {
    float wy = (oy == 0) ? 0.5 : 0.25;
    for (int ox = -1; ox <= 1; ox++) {
      float wx = (ox == 0) ? 0.5 : 0.25;
      vec2 uv = clamp(v_uv + vec2(float(ox), float(oy)) * u_texel_size, vec2(0.0), vec2(1.0));
      float v = sqrt(max(luma709(texture(u_tex, uv).rgb), 0.0));
      float diff = v - pc;
      float w = wx * wy * exp(-diff * diff * inv_2s2);
      wsum += w;
      acc += v * w;
    }
  }
  float p_step1 = acc / max(wsum, 1e-6);
  // Preserve exact original RGB in .rgb and carry step-1 perceptual luma in .a!
  fragColor = vec4(c, p_step1);
}
`;

const LUMA_DENOISE_STEP_FS = `${GLSL_HEADER}
${GLSL_COMMON}

uniform sampler2D u_tex; // .rgb = orig RGB, .a = p_in
uniform vec2 u_texel_size;
uniform float u_strength;
uniform float u_step;

in vec2 v_uv;
out vec4 fragColor;

void main() {
  vec4 center = texture(u_tex, v_uv);
  float pc = center.a;
  float sigma = 0.024 + 0.092 * u_strength;
  float inv_2s2 = 1.0 / max(2.0 * sigma * sigma, 1e-7);

  float wsum = 0.0;
  float acc = 0.0;
  for (int oy = -1; oy <= 1; oy++) {
    float wy = (oy == 0) ? 0.5 : 0.25;
    for (int ox = -1; ox <= 1; ox++) {
      float wx = (ox == 0) ? 0.5 : 0.25;
      vec2 uv = clamp(v_uv + vec2(float(ox), float(oy)) * u_step * u_texel_size, vec2(0.0), vec2(1.0));
      float v = texture(u_tex, uv).a;
      float diff = v - pc;
      float w = wx * wy * exp(-diff * diff * inv_2s2);
      wsum += w;
      acc += v * w;
    }
  }
  float p_next = acc / max(wsum, 1e-6);
  fragColor = vec4(center.rgb, p_next);
}
`;

const LUMA_DENOISE_FINAL_FS = `${GLSL_HEADER}
${GLSL_COMMON}

uniform sampler2D u_tex; // .rgb = orig RGB, .a = p_step2
uniform vec2 u_texel_size;
uniform float u_strength;

in vec2 v_uv;
out vec4 fragColor;

void main() {
  vec4 center = texture(u_tex, v_uv);
  vec3 orig = center.rgb;
  float orig_y = max(luma709(orig), 0.0);
  if (orig_y < 1e-6) {
    fragColor = vec4(orig, 1.0);
    return;
  }
  float pc = center.a;
  float sigma = 0.024 + 0.092 * u_strength;
  float inv_2s2 = 1.0 / max(2.0 * sigma * sigma, 1e-7);

  float wsum = 0.0;
  float acc = 0.0;
  for (int oy = -1; oy <= 1; oy++) {
    float wy = (oy == 0) ? 0.5 : 0.25;
    for (int ox = -1; ox <= 1; ox++) {
      float wx = (ox == 0) ? 0.5 : 0.25;
      vec2 uv = clamp(v_uv + vec2(float(ox) * 4.0, float(oy) * 4.0) * u_texel_size, vec2(0.0), vec2(1.0));
      float v = texture(u_tex, uv).a;
      float diff = v - pc;
      float w = wx * wy * exp(-diff * diff * inv_2s2);
      wsum += w;
      acc += v * w;
    }
  }
  float p_final = acc / max(wsum, 1e-6);
  float y_denoised = p_final * p_final;
  float target_y = mix(orig_y, y_denoised, u_strength);
  float ratio = clamp(target_y / orig_y, 0.25, 4.0);
  fragColor = vec4(max(orig * ratio, vec3(0.0)), 1.0);
}
`;

// ---- Pass 5: Stage 12b Post-Denoise USM + PCG32 Grain + Stage 13 C1 Roll-off + Stage 14 sRGB ----
const PASS5_DETAIL_FINAL_FS = `${GLSL_HEADER}
${GLSL_COMMON}

uniform sampler2D u_tex;
uniform vec2 u_texel_size;
uniform float u_aspect;

uniform float u_sharpness;
uniform float u_sharpness_mask;

uniform float u_grain_amount;
uniform float u_grain_size;
uniform float u_grain_roughness;

in vec2 v_uv;
out vec4 fragColor;

float pcg_hash_2d(uint ix, uint iy, uint seed) {
  uint state = ix * 747796405u + iy * 2891336453u + seed * 1664525u + 2891336453u;
  uint shift = (state >> 28u) + 4u;
  uint word = ((state >> shift) ^ state) * 277803737u;
  uint out_v = (word >> 22u) ^ word;
  return float(out_v >> 8u) * (1.0 / 16777216.0);
}

float value_noise_2d(float gx, float gy, uint seed) {
  float fx_fl = floor(gx);
  float fy_fl = floor(gy);
  uint ix = uint(int(fx_fl));
  uint iy = uint(int(fy_fl));
  float tx = gx - fx_fl;
  float ty = gy - fy_fl;
  float sx = tx * tx * (3.0 - 2.0 * tx);
  float sy = ty * ty * (3.0 - 2.0 * ty);

  float h00 = pcg_hash_2d(ix, iy, seed);
  float h10 = pcg_hash_2d(ix + 1u, iy, seed);
  float h01 = pcg_hash_2d(ix, iy + 1u, seed);
  float h11 = pcg_hash_2d(ix + 1u, iy + 1u, seed);

  float top = h00 + (h10 - h00) * sx;
  float bot = h01 + (h11 - h01) * sx;
  return (top + (bot - top) * sy) - 0.5;
}

float soft_rolloff_ch(float x) {
  if (x <= 0.985) return max(x, 0.0);
  if (x >= 1.015) return 1.0;
  float u = (x - 0.985) / 0.03;
  return 0.985 + 0.015 * (2.0 * u - u * u);
}

void main() {
  vec3 c = texture(u_tex, v_uv).rgb;

  // Stage 12b: Post-Denoise Luma Edge-Masked 3x3 USM (matches apply_unsharp_mask in pipeline.rs)
  if (u_sharpness > 1e-4) {
    vec2 dx = vec2(u_texel_size.x, 0.0);
    vec2 dy = vec2(0.0, u_texel_size.y);
    float yc = luma709(c);
    float y_blur = (
      luma709(texture(u_tex, clamp(v_uv - dx + dy, vec2(0.0), vec2(1.0))).rgb) +
      2.0 * luma709(texture(u_tex, clamp(v_uv + dy, vec2(0.0), vec2(1.0))).rgb) +
      luma709(texture(u_tex, clamp(v_uv + dx + dy, vec2(0.0), vec2(1.0))).rgb) +
      2.0 * luma709(texture(u_tex, clamp(v_uv - dx, vec2(0.0), vec2(1.0))).rgb) +
      4.0 * yc +
      2.0 * luma709(texture(u_tex, clamp(v_uv + dx, vec2(0.0), vec2(1.0))).rgb) +
      luma709(texture(u_tex, clamp(v_uv - dx - dy, vec2(0.0), vec2(1.0))).rgb) +
      2.0 * luma709(texture(u_tex, clamp(v_uv - dy, vec2(0.0), vec2(1.0))).rgb) +
      luma709(texture(u_tex, clamp(v_uv + dx - dy, vec2(0.0), vec2(1.0))).rgb)
    ) * (1.0 / 16.0);
    float hp = yc - y_blur;
    float mask_thresh = (u_sharpness_mask / 100.0) * 0.08;
    float edge_w = mask_thresh > 1e-6
      ? smoothstep(mask_thresh * 0.5, mask_thresh * 2.0, abs(hp))
      : 1.0;
    float delta = hp * (u_sharpness / 100.0) * 0.9 * edge_w;
    c = max(c + vec3(delta), vec3(0.0));
  }

  // Stage 12c: Perceptual Organic Film Grain (sRGB luminance-ratio + shadow/highlight bell roll-off)
  if (u_grain_amount > 1e-4) {
    vec2 uv_top = vec2(v_uv.x, 1.0 - v_uv.y);
    float grid = 2048.0 / max(u_grain_size * 0.08, 1.0);
    float gsx = u_aspect >= 1.0 ? grid : (grid * u_aspect);
    float gsy = u_aspect >= 1.0 ? (grid / max(u_aspect, 1e-4)) : grid;
    float gx = uv_top.x * gsx;
    float gy = uv_top.y * gsy;
    float r_f = clamp(u_grain_roughness / 100.0, 0.0, 1.0);
    float n1 = (value_noise_2d(gx, gy, 1u) + value_noise_2d(gx + 37.1, gy + 59.3, 3u)) * 1.41421356;
    float n2 = (value_noise_2d(gx * 2.13 + 17.3, gy * 2.13 + 31.7, 2u) + value_noise_2d(gx * 2.13 + 83.7, gy * 2.13 + 19.1, 4u)) * 1.41421356;
    float n = n1 * (1.0 - 0.45 * r_f) + n2 * (0.45 * r_f);
    float orig_y = max(luma709(c), 0.0);
    float y_srgb = srgb_oetf_ch(clamp(orig_y, 0.0, 1.0));
    float bell = smoothstep(0.06, 0.32, y_srgb) * (1.0 - smoothstep(0.68, 0.96, y_srgb));
    float delta_srgb = n * (u_grain_amount / 100.0) * 0.068 * bell;
    float new_y_srgb = clamp(y_srgb + delta_srgb, 0.0, 1.0);
    float new_y_lin = srgb_eotf_ch(new_y_srgb);
    if (orig_y > 1e-5) {
      float ratio = clamp(new_y_lin / orig_y, 0.25, 4.0);
      c = max(c * ratio, vec3(0.0));
    } else {
      c = max(c + vec3(new_y_lin - orig_y), vec3(0.0));
    }
  }

  // Stage 13: C1 Soft Highlight Roll-off
  c = vec3(soft_rolloff_ch(c.r), soft_rolloff_ch(c.g), soft_rolloff_ch(c.b));

  // Stage 14: Gamut Encode (sRGB OETF)
  vec3 srgb = srgb_oetf(clamp(c, 0.0, 1.0));
  fragColor = vec4(srgb, 1.0);
}
`;

// ---- Pass 6: Display Stage Presentation (Screen-Space Split Seam, Zebra, Mask Overlay) ----
const DISPLAY_FS = `${GLSL_HEADER}
${GLSL_COMMON}

uniform sampler2D u_after_tex;
uniform sampler2D u_before_tex;
uniform sampler2D u_overlay_mask;
uniform int u_has_overlay_mask;
uniform int u_overlay_style;

uniform vec2 u_canvas_size;
uniform vec2 u_img_size;
uniform float u_zoom;
uniform vec2 u_pan;
uniform vec3 u_stage_bg;

uniform int u_split_mode; // 0=off, 1=vertical, 2=horizontal
uniform float u_split_pos;
uniform int u_split_swap;
uniform int u_show_original;
uniform int u_show_zebra;

uniform vec4 u_crop;
uniform float u_angle_rad;
uniform int u_rot90;
uniform vec2 u_flip_hv;
uniform float u_src_aspect;

in vec2 v_uv;
out vec4 fragColor;

void main() {
  vec2 avail = max(u_canvas_size - vec2(24.0), vec2(1.0));
  float scale = min(avail.x / max(u_img_size.x, 1.0), avail.y / max(u_img_size.y, 1.0)) * u_zoom;
  vec2 disp_size = u_img_size * scale;

  vec2 frag_px = v_uv * u_canvas_size;
  vec2 center = u_canvas_size * 0.5 + u_pan;
  vec2 img_uv = (frag_px - (center - disp_size * 0.5)) / disp_size;

  vec2 border_px = abs(frag_px - center) - disp_size * 0.5;
  if (img_uv.x < 0.0 || img_uv.x > 1.0 || img_uv.y < 0.0 || img_uv.y > 1.0) {
    float edge_dist = max(border_px.x, border_px.y);
    if (edge_dist >= 0.0 && edge_dist <= 1.0) {
      fragColor = vec4(mix(u_stage_bg, vec3(1.0), 0.08), 1.0);
    } else {
      fragColor = vec4(u_stage_bg, 1.0);
    }
    return;
  }

  vec3 after_col = texture(u_after_tex, img_uv).rgb;
  vec3 before_col = texture(u_before_tex, img_uv).rgb;

  bool use_before = (u_show_original != 0);
  if (!use_before && u_split_mode != 0) {
    // Screen-normalized coordinates match DOM split handle 1:1 across any aspect ratio or zoom/pan!
    float axis = (u_split_mode == 1) ? v_uv.x : (1.0 - v_uv.y);
    bool left_side = axis < u_split_pos;
    use_before = (u_split_swap != 0) ? !left_side : left_side;
  }

  vec3 col = use_before ? before_col : after_col;

  if (u_show_zebra != 0) {
    float stripe = step(0.5, fract((gl_FragCoord.x + gl_FragCoord.y) * 0.125));
    float hi = max(col.r, max(col.g, col.b));
    float lo = luma709(col);
    if (hi >= 0.992 && stripe > 0.5) {
      col = mix(col, vec3(0.878, 0.282, 0.282), 0.82);
    } else if (lo < 0.02 && stripe > 0.5) {
      col = mix(col, vec3(0.267, 0.525, 0.878), 0.82);
    }
  }

  if (u_has_overlay_mask != 0) {
    vec2 uv_top = vec2(img_uv.x, 1.0 - img_uv.y);
    vec2 uv_src = inv_geometry(uv_top, u_crop, u_angle_rad, u_rot90, u_flip_hv, u_src_aspect);
    if (uv_src.x >= 0.0 && uv_src.x <= 1.0 && uv_src.y >= 0.0 && uv_src.y <= 1.0) {
      float m = texture(u_overlay_mask, uv_src).r;
      if (u_overlay_style == 0) {
        col = mix(col, vec3(0.855, 0.267, 0.325), m * 0.42);
      } else if (u_overlay_style == 1) {
        col = mix(col, vec3(0.267, 0.776, 0.502), m * 0.40);
      } else {
        vec2 ts = vec2(1.0 / 256.0);
        float gx = texture(u_overlay_mask, uv_src + vec2(ts.x, 0.0)).r -
                   texture(u_overlay_mask, uv_src - vec2(ts.x, 0.0)).r;
        float gy = texture(u_overlay_mask, uv_src + vec2(0.0, ts.y)).r -
                   texture(u_overlay_mask, uv_src - vec2(0.0, ts.y)).r;
        float contour = smoothstep(0.08, 0.32, length(vec2(gx, gy)));
        col = mix(col, vec3(0.96), contour * 0.88);
      }
    }
  }

  fragColor = vec4(col, 1.0);
}
`;

// ---- Passthrough & Aspect-Preserving Center-Cover Blit ----
const BLIT_FS = `${GLSL_HEADER}
uniform sampler2D u_tex;
in vec2 v_uv;
out vec4 fragColor;
void main() {
  fragColor = texture(u_tex, v_uv);
}
`;

const COVER_BLIT_FS = `${GLSL_HEADER}
uniform sampler2D u_tex;
uniform float u_src_aspect;
uniform float u_dst_aspect;
in vec2 v_uv;
out vec4 fragColor;
void main() {
  vec2 uv = v_uv;
  if (u_src_aspect > u_dst_aspect) {
    float scale = u_dst_aspect / max(u_src_aspect, 1e-4);
    uv.x = (uv.x - 0.5) * scale + 0.5;
  } else {
    float scale = u_src_aspect / max(u_dst_aspect, 1e-4);
    uv.y = (uv.y - 0.5) * scale + 0.5;
  }
  fragColor = texture(u_tex, clamp(uv, vec2(0.0), vec2(1.0)));
}
`;

// ============================================================================
// WebGL2 Single-Context Engine Class
// ============================================================================

export class DarkroomWebGLEngine {
  private readonly canvas: HTMLCanvasElement;
  private readonly gl: WebGL2RenderingContext;
  public readonly capabilities: EngineCapabilities;

  private readonly emptyVao: WebGLVertexArrayObject;
  private readonly progPass1: WebGLProgram;
  private readonly progPyrResample: WebGLProgram;
  private readonly progBlur: WebGLProgram;
  private readonly progPass3: WebGLProgram;
  private readonly progPass4: WebGLProgram;
  private readonly progChromaH: WebGLProgram;
  private readonly progChromaV: WebGLProgram;
  private readonly progLumaInit: WebGLProgram;
  private readonly progLumaStep: WebGLProgram;
  private readonly progLumaFinal: WebGLProgram;
  private readonly progPass5: WebGLProgram;
  private readonly progDisplay: WebGLProgram;
  private readonly progBlit: WebGLProgram;
  private readonly progCoverBlit: WebGLProgram;

  private sourceTex: WebGLTexture | null = null;
  private sourceWidth = 0;
  private sourceHeight = 0;
  private assetRevision = 0;

  private curveTex: WebGLTexture;
  private lutTex: WebGLTexture;
  private lutSize = 0;
  private lutDomainMin: [number, number, number] = [0, 0, 0];
  private lutDomainMax: [number, number, number] = [1, 1, 1];
  private loadedLookId: string | null = null;
  private customLuts = new Map<string, Lut3DData>();

  private maskTextures = new Map<RegionKind, WebGLTexture>();
  private dummyMaskTex: WebGLTexture;

  private fboA: FboTarget | null = null;
  private fboB: FboTarget | null = null;
  private fboC: FboTarget | null = null; // 3rd ping-pong slot for clean chroma denoise V pass
  private finalFbo: FboTarget | null = null;
  private beforeFbo: FboTarget | null = null;
  private pyrA: FboTarget | null = null;
  private pyrB: FboTarget | null = null;
  private histFbo: FboTarget | null = null;
  private histBuf = new Uint8Array(128 * 128 * 4);

  private beforeRecipeSignature = "";
  private lastCurveSignature = "";
  private lastTelemetryTime = 0;
  private disposed = false;

  constructor(canvas: HTMLCanvasElement) {
    this.canvas = canvas;
    const gl = canvas.getContext("webgl2", {
      alpha: false,
      antialias: false,
      depth: false,
      stencil: false,
      premultipliedAlpha: false,
      preserveDrawingBuffer: false,
      powerPreference: "high-performance",
    });
    if (!gl) {
      throw new Error("当前浏览器环境不支持 WebGL2，无法启动 Kroma 暗房引擎");
    }
    this.gl = gl;

    const extFloat = gl.getExtension("EXT_color_buffer_float");
    const extFloatLinear = gl.getExtension("OES_texture_float_linear");
    const debugExt = gl.getExtension("WEBGL_debug_renderer_info");
    const rendererName = debugExt
      ? String(gl.getParameter(debugExt.UNMASKED_RENDERER_WEBGL))
      : String(gl.getParameter(gl.RENDERER));

    let floatRenderable = Boolean(extFloat);
    if (floatRenderable) {
      const probeTex = gl.createTexture();
      const probeFbo = gl.createFramebuffer();
      if (probeTex && probeFbo) {
        gl.bindTexture(gl.TEXTURE_2D, probeTex);
        gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MIN_FILTER, gl.LINEAR);
        gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MAG_FILTER, gl.LINEAR);
        gl.texImage2D(gl.TEXTURE_2D, 0, gl.RGBA16F, 4, 4, 0, gl.RGBA, gl.HALF_FLOAT, null);
        gl.bindFramebuffer(gl.FRAMEBUFFER, probeFbo);
        gl.framebufferTexture2D(gl.FRAMEBUFFER, gl.COLOR_ATTACHMENT0, gl.TEXTURE_2D, probeTex, 0);
        floatRenderable = gl.checkFramebufferStatus(gl.FRAMEBUFFER) === gl.FRAMEBUFFER_COMPLETE;
        gl.bindFramebuffer(gl.FRAMEBUFFER, null);
        gl.deleteFramebuffer(probeFbo);
        gl.deleteTexture(probeTex);
      } else {
        floatRenderable = false;
      }
    }

    this.capabilities = {
      webgl2: true,
      colorBufferFloat: floatRenderable,
      textureFloatLinear: Boolean(extFloatLinear),
      degraded: !floatRenderable,
      maxTextureSize: Number(gl.getParameter(gl.MAX_TEXTURE_SIZE)),
      rendererName,
    };

    const vao = gl.createVertexArray();
    if (!vao) throw new Error("Failed to create WebGL2 VAO");
    this.emptyVao = vao;

    this.progPass1 = this.compileProgram(FULLSCREEN_VS, PASS1_FS, "Pass1");
    this.progPyrResample = this.compileProgram(FULLSCREEN_VS, PYRAMID_RESAMPLE_FS, "PyrResample");
    this.progBlur = this.compileProgram(FULLSCREEN_VS, BLUR_FS, "Blur256");
    this.progPass3 = this.compileProgram(FULLSCREEN_VS, PASS3_MID_FS, "Pass3Mid");
    this.progPass4 = this.compileProgram(FULLSCREEN_VS, PASS4_LOCAL_LUT_FS, "Pass4LocalLut");
    this.progChromaH = this.compileProgram(FULLSCREEN_VS, CHROMA_DENOISE_H_FS, "ChromaDenoiseH");
    this.progChromaV = this.compileProgram(FULLSCREEN_VS, CHROMA_DENOISE_V_FS, "ChromaDenoiseV");
    this.progLumaInit = this.compileProgram(FULLSCREEN_VS, LUMA_DENOISE_INIT_FS, "LumaDenoiseInit");
    this.progLumaStep = this.compileProgram(FULLSCREEN_VS, LUMA_DENOISE_STEP_FS, "LumaDenoiseStep");
    this.progLumaFinal = this.compileProgram(FULLSCREEN_VS, LUMA_DENOISE_FINAL_FS, "LumaDenoiseFinal");
    this.progPass5 = this.compileProgram(FULLSCREEN_VS, PASS5_DETAIL_FINAL_FS, "Pass5Detail");
    this.progDisplay = this.compileProgram(FULLSCREEN_VS, DISPLAY_FS, "Display");
    this.progBlit = this.compileProgram(FULLSCREEN_VS, BLIT_FS, "Blit");
    this.progCoverBlit = this.compileProgram(FULLSCREEN_VS, COVER_BLIT_FS, "CoverBlit");

    // Initialize 256x1 RGBA32F curve texture
    this.curveTex = gl.createTexture()!;
    gl.bindTexture(gl.TEXTURE_2D, this.curveTex);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MIN_FILTER, gl.NEAREST);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MAG_FILTER, gl.NEAREST);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_S, gl.CLAMP_TO_EDGE);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_T, gl.CLAMP_TO_EDGE);

    // Initialize 3D LUT texture (RGBA16F + GL_NEAREST + texelFetch)
    this.lutTex = gl.createTexture()!;
    gl.bindTexture(gl.TEXTURE_3D, this.lutTex);
    gl.texParameteri(gl.TEXTURE_3D, gl.TEXTURE_MIN_FILTER, gl.NEAREST);
    gl.texParameteri(gl.TEXTURE_3D, gl.TEXTURE_MAG_FILTER, gl.NEAREST);
    gl.texParameteri(gl.TEXTURE_3D, gl.TEXTURE_WRAP_S, gl.CLAMP_TO_EDGE);
    gl.texParameteri(gl.TEXTURE_3D, gl.TEXTURE_WRAP_T, gl.CLAMP_TO_EDGE);
    gl.texParameteri(gl.TEXTURE_3D, gl.TEXTURE_WRAP_R, gl.CLAMP_TO_EDGE);

    // Dummy 1x1 R8 zero mask texture
    this.dummyMaskTex = gl.createTexture()!;
    gl.bindTexture(gl.TEXTURE_2D, this.dummyMaskTex);
    gl.pixelStorei(gl.UNPACK_ALIGNMENT, 1);
    gl.texImage2D(gl.TEXTURE_2D, 0, gl.R8, 1, 1, 0, gl.RED, gl.UNSIGNED_BYTE, new Uint8Array([0]));
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MIN_FILTER, gl.LINEAR);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MAG_FILTER, gl.LINEAR);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_S, gl.CLAMP_TO_EDGE);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_T, gl.CLAMP_TO_EDGE);

    // Allocate 128x128 RGBA8 histogram FBO
    this.histFbo = this.createFbo(128, 128, false);
  }

  private compileShader(type: number, source: string, label: string): WebGLShader {
    const gl = this.gl;
    const shader = gl.createShader(type);
    if (!shader) throw new Error(`Unable to create shader ${label}`);
    gl.shaderSource(shader, source);
    gl.compileShader(shader);
    if (!gl.getShaderParameter(shader, gl.COMPILE_STATUS)) {
      const log = gl.getShaderInfoLog(shader);
      gl.deleteShader(shader);
      throw new Error(`Shader compile error [${label}]: ${log}`);
    }
    return shader;
  }

  private compileProgram(vsSrc: string, fsSrc: string, label: string): WebGLProgram {
    const gl = this.gl;
    const vs = this.compileShader(gl.VERTEX_SHADER, vsSrc, `${label}.vs`);
    const fs = this.compileShader(gl.FRAGMENT_SHADER, fsSrc, `${label}.fs`);
    const prog = gl.createProgram()!;
    gl.attachShader(prog, vs);
    gl.attachShader(prog, fs);
    gl.linkProgram(prog);
    gl.deleteShader(vs);
    gl.deleteShader(fs);
    if (!gl.getProgramParameter(prog, gl.LINK_STATUS)) {
      const log = gl.getProgramInfoLog(prog);
      gl.deleteProgram(prog);
      throw new Error(`Program link error [${label}]: ${log}`);
    }
    return prog;
  }

  private createFbo(width: number, height: number, wantFloat: boolean): FboTarget {
    const gl = this.gl;
    let useFloat = wantFloat && this.capabilities.colorBufferFloat;
    const tex = gl.createTexture()!;
    gl.bindTexture(gl.TEXTURE_2D, tex);
    // WebGL2 core guarantees GL_LINEAR filtering on RGBA16F textures (no OES_texture_float_linear needed)
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MIN_FILTER, gl.LINEAR);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MAG_FILTER, gl.LINEAR);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_S, gl.CLAMP_TO_EDGE);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_T, gl.CLAMP_TO_EDGE);

    const fbo = gl.createFramebuffer()!;
    gl.bindFramebuffer(gl.FRAMEBUFFER, fbo);

    if (useFloat) {
      gl.texImage2D(gl.TEXTURE_2D, 0, gl.RGBA16F, width, height, 0, gl.RGBA, gl.HALF_FLOAT, null);
      gl.framebufferTexture2D(gl.FRAMEBUFFER, gl.COLOR_ATTACHMENT0, gl.TEXTURE_2D, tex, 0);
      if (gl.checkFramebufferStatus(gl.FRAMEBUFFER) !== gl.FRAMEBUFFER_COMPLETE) {
        useFloat = false;
        this.capabilities.colorBufferFloat = false;
        this.capabilities.degraded = true;
        gl.texImage2D(gl.TEXTURE_2D, 0, gl.RGBA8, width, height, 0, gl.RGBA, gl.UNSIGNED_BYTE, null);
        gl.framebufferTexture2D(gl.FRAMEBUFFER, gl.COLOR_ATTACHMENT0, gl.TEXTURE_2D, tex, 0);
      }
    } else {
      gl.texImage2D(gl.TEXTURE_2D, 0, gl.RGBA8, width, height, 0, gl.RGBA, gl.UNSIGNED_BYTE, null);
      gl.framebufferTexture2D(gl.FRAMEBUFFER, gl.COLOR_ATTACHMENT0, gl.TEXTURE_2D, tex, 0);
    }

    gl.bindFramebuffer(gl.FRAMEBUFFER, null);
    return { fbo, tex, width, height, isFloat: useFloat };
  }

  private destroyFbo(target: FboTarget | null): void {
    if (!target) return;
    this.gl.deleteFramebuffer(target.fbo);
    this.gl.deleteTexture(target.tex);
  }

  private ensureWorkFbos(width: number, height: number): void {
    const w = Math.max(1, Math.min(width, 2048));
    const h = Math.max(1, Math.min(height, 2048));
    if (this.fboA && this.fboA.width === w && this.fboA.height === h) return;

    this.destroyFbo(this.fboA);
    this.destroyFbo(this.fboB);
    this.destroyFbo(this.fboC);
    this.destroyFbo(this.finalFbo);
    this.destroyFbo(this.beforeFbo);
    this.destroyFbo(this.pyrA);
    this.destroyFbo(this.pyrB);

    this.fboA = this.createFbo(w, h, true);
    this.fboB = this.createFbo(w, h, true);
    this.fboC = this.createFbo(w, h, true);
    this.finalFbo = this.createFbo(w, h, false);
    this.beforeFbo = this.createFbo(w, h, false);

    // Exact 256px long-edge pyramid dimensions matching pipeline.rs:461-472 (short edge lower bound = 1)
    const PYR_LONG = 256;
    const pw = w >= h ? PYR_LONG : Math.max(1, Math.round((PYR_LONG * w) / Math.max(h, 1)));
    const ph = w >= h ? Math.max(1, Math.round((PYR_LONG * h) / Math.max(w, 1))) : PYR_LONG;
    this.pyrA = this.createFbo(pw, ph, true);
    this.pyrB = this.createFbo(pw, ph, true);
    this.beforeRecipeSignature = "";
  }

  /**
   * Upload source image as SRGB8_ALPHA8 (hardware EOTF prior to bilinear filtering!)
   * with UNPACK_COLORSPACE_CONVERSION_WEBGL = NONE. Clears stale masks from any prior asset.
   */
  public setSourceImage(
    source: HTMLImageElement | HTMLCanvasElement | ImageBitmap,
  ): { width: number; height: number } {
    const gl = this.gl;
    const width = "naturalWidth" in source ? source.naturalWidth : source.width;
    const height = "naturalHeight" in source ? source.naturalHeight : source.height;

    // Clear stale region masks from prior asset immediately so they can never bleed into the new asset
    this.clearRegionMasks();

    if (!this.sourceTex) {
      this.sourceTex = gl.createTexture()!;
    }
    gl.bindTexture(gl.TEXTURE_2D, this.sourceTex);
    gl.pixelStorei(gl.UNPACK_COLORSPACE_CONVERSION_WEBGL, gl.NONE);
    gl.pixelStorei(gl.UNPACK_PREMULTIPLY_ALPHA_WEBGL, 0);
    gl.pixelStorei(gl.UNPACK_FLIP_Y_WEBGL, 0);
    gl.pixelStorei(gl.UNPACK_ALIGNMENT, 4);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MIN_FILTER, gl.LINEAR);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MAG_FILTER, gl.LINEAR);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_S, gl.CLAMP_TO_EDGE);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_T, gl.CLAMP_TO_EDGE);
    gl.texImage2D(gl.TEXTURE_2D, 0, gl.SRGB8_ALPHA8, gl.RGBA, gl.UNSIGNED_BYTE, source);

    this.sourceWidth = width;
    this.sourceHeight = height;
    this.assetRevision++;
    this.beforeRecipeSignature = "";
    this.ensureWorkFbos(width, height);
    return { width, height };
  }

  public hasSource(): boolean {
    return this.sourceTex !== null && this.sourceWidth > 0 && this.sourceHeight > 0;
  }

  public setRegionMaskRaw(
    region: RegionKind,
    width: number,
    height: number,
    data: Uint8Array,
  ): void {
    const gl = this.gl;
    let tex = this.maskTextures.get(region);
    if (!tex) {
      tex = gl.createTexture()!;
      this.maskTextures.set(region, tex);
    }
    gl.bindTexture(gl.TEXTURE_2D, tex);
    gl.pixelStorei(gl.UNPACK_COLORSPACE_CONVERSION_WEBGL, gl.NONE);
    gl.pixelStorei(gl.UNPACK_PREMULTIPLY_ALPHA_WEBGL, 0);
    gl.pixelStorei(gl.UNPACK_FLIP_Y_WEBGL, 0);
    gl.pixelStorei(gl.UNPACK_ALIGNMENT, 1);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MIN_FILTER, gl.LINEAR);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MAG_FILTER, gl.LINEAR);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_S, gl.CLAMP_TO_EDGE);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_T, gl.CLAMP_TO_EDGE);
    gl.texImage2D(gl.TEXTURE_2D, 0, gl.R8, width, height, 0, gl.RED, gl.UNSIGNED_BYTE, data);
    this.assetRevision++;
  }

  public setRegionMaskImage(
    region: RegionKind,
    source: ImageBitmap | HTMLImageElement | HTMLCanvasElement,
  ): void {
    const gl = this.gl;
    let tex = this.maskTextures.get(region);
    if (!tex) {
      tex = gl.createTexture()!;
      this.maskTextures.set(region, tex);
    }
    gl.bindTexture(gl.TEXTURE_2D, tex);
    gl.pixelStorei(gl.UNPACK_COLORSPACE_CONVERSION_WEBGL, gl.NONE);
    gl.pixelStorei(gl.UNPACK_PREMULTIPLY_ALPHA_WEBGL, 0);
    gl.pixelStorei(gl.UNPACK_FLIP_Y_WEBGL, 0);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MIN_FILTER, gl.LINEAR);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MAG_FILTER, gl.LINEAR);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_S, gl.CLAMP_TO_EDGE);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_T, gl.CLAMP_TO_EDGE);
    gl.texImage2D(gl.TEXTURE_2D, 0, gl.R8, gl.RED, gl.UNSIGNED_BYTE, source);
    this.assetRevision++;
  }

  public clearRegionMasks(): void {
    for (const tex of this.maskTextures.values()) {
      this.gl.deleteTexture(tex);
    }
    this.maskTextures.clear();
    this.assetRevision++;
  }

  public registerLookLut(lookId: string, lut: Lut3DData): void {
    this.customLuts.set(lookId, lut);
    if (this.loadedLookId === lookId) {
      this.loadedLookId = null;
    }
    this.assetRevision++;
  }

  private ensureLookTexture(lookId: string | null): boolean {
    if (!lookId) return false;
    if (this.loadedLookId === lookId && this.lutSize >= 2) return true;

    let lut = this.customLuts.get(lookId);
    if (!lut) {
      // Never synthesize an identity LUT for unregistered `custom:` or unknown look IDs!
      if (lookId.startsWith("custom:") || !BUILTIN_LOOK_IDS.has(lookId)) {
        return false;
      }
      lut = buildBuiltinLut3D(lookId, 17);
    }
    const gl = this.gl;
    gl.bindTexture(gl.TEXTURE_3D, this.lutTex);
    gl.pixelStorei(gl.UNPACK_COLORSPACE_CONVERSION_WEBGL, gl.NONE);
    gl.pixelStorei(gl.UNPACK_ALIGNMENT, 4);
    gl.texImage3D(
      gl.TEXTURE_3D,
      0,
      gl.RGBA16F,
      lut.size,
      lut.size,
      lut.size,
      0,
      gl.RGBA,
      gl.FLOAT,
      lut.data,
    );
    this.lutSize = lut.size;
    this.lutDomainMin = lut.domainMin;
    this.lutDomainMax = lut.domainMax;
    this.loadedLookId = lookId;
    return true;
  }

  private ensureCurveTexture(recipe: EditRecipe): boolean {
    const hasCurve =
      recipe.curve.rgb.length >= 2 ||
      recipe.curve.red.length >= 2 ||
      recipe.curve.green.length >= 2 ||
      recipe.curve.blue.length >= 2;
    if (!hasCurve) return false;

    const sig = JSON.stringify(recipe.curve);
    if (sig === this.lastCurveSignature) return true;
    this.lastCurveSignature = sig;

    const rgb = buildMonotoneCurveLut(recipe.curve.rgb);
    const r = buildMonotoneCurveLut(recipe.curve.red);
    const g = buildMonotoneCurveLut(recipe.curve.green);
    const b = buildMonotoneCurveLut(recipe.curve.blue);
    const packed = new Float32Array(256 * 4);
    for (let i = 0; i < 256; i++) {
      packed[i * 4] = rgb[i];
      packed[i * 4 + 1] = r[i];
      packed[i * 4 + 2] = g[i];
      packed[i * 4 + 3] = b[i];
    }

    const gl = this.gl;
    gl.bindTexture(gl.TEXTURE_2D, this.curveTex);
    gl.pixelStorei(gl.UNPACK_ALIGNMENT, 4);
    gl.texImage2D(gl.TEXTURE_2D, 0, gl.RGBA32F, 256, 1, 0, gl.RGBA, gl.FLOAT, packed);
    return true;
  }

  private computeOutputDims(recipe: EditRecipe, ignoreCrop: boolean): { w: number; h: number } {
    const rotSwap = recipe.geometry.rotate_90 === 90 || recipe.geometry.rotate_90 === 270;
    const baseW = rotSwap ? this.sourceHeight : this.sourceWidth;
    const baseH = rotSwap ? this.sourceWidth : this.sourceHeight;
    const cw = ignoreCrop ? 1.0 : recipe.geometry.crop.width;
    const ch = ignoreCrop ? 1.0 : recipe.geometry.crop.height;
    const rawW = Math.max(1, Math.round(baseW * cw));
    const rawH = Math.max(1, Math.round(baseH * ch));
    const maxEdge = Math.max(rawW, rawH);
    if (maxEdge <= 2048) return { w: rawW, h: rawH };
    const s = 2048 / maxEdge;
    return { w: Math.max(1, Math.round(rawW * s)), h: Math.max(1, Math.round(rawH * s)) };
  }

  private runPyramidBlur(sourceFbo: FboTarget): void {
    const gl = this.gl;
    const pA = this.pyrA!;
    const pB = this.pyrB!;

    // Single exact integer-bin area-average resample (or bilinear upsample) matching pipeline.rs:475-516
    gl.bindFramebuffer(gl.FRAMEBUFFER, pA.fbo);
    gl.viewport(0, 0, pA.width, pA.height);
    gl.useProgram(this.progPyrResample);
    gl.activeTexture(gl.TEXTURE0);
    gl.bindTexture(gl.TEXTURE_2D, sourceFbo.tex);
    gl.uniform1i(gl.getUniformLocation(this.progPyrResample, "u_tex"), 0);
    gl.uniform2i(
      gl.getUniformLocation(this.progPyrResample, "u_src_dim"),
      sourceFbo.width,
      sourceFbo.height,
    );
    gl.uniform2i(gl.getUniformLocation(this.progPyrResample, "u_dst_dim"), pA.width, pA.height);
    gl.drawArrays(gl.TRIANGLES, 0, 3);

    // Horizontal exact normalized 13-tap Gaussian blur pA -> pB
    gl.bindFramebuffer(gl.FRAMEBUFFER, pB.fbo);
    gl.viewport(0, 0, pB.width, pB.height);
    gl.useProgram(this.progBlur);
    gl.activeTexture(gl.TEXTURE0);
    gl.bindTexture(gl.TEXTURE_2D, pA.tex);
    gl.uniform1i(gl.getUniformLocation(this.progBlur, "u_tex"), 0);
    gl.uniform2i(gl.getUniformLocation(this.progBlur, "u_dim"), pA.width, pA.height);
    gl.uniform2i(gl.getUniformLocation(this.progBlur, "u_step"), 1, 0);
    gl.drawArrays(gl.TRIANGLES, 0, 3);

    // Vertical exact normalized 13-tap Gaussian blur pB -> pA
    gl.bindFramebuffer(gl.FRAMEBUFFER, pA.fbo);
    gl.viewport(0, 0, pA.width, pA.height);
    gl.activeTexture(gl.TEXTURE0);
    gl.bindTexture(gl.TEXTURE_2D, pB.tex);
    gl.uniform2i(gl.getUniformLocation(this.progBlur, "u_dim"), pB.width, pB.height);
    gl.uniform2i(gl.getUniformLocation(this.progBlur, "u_step"), 0, 1);
    gl.drawArrays(gl.TRIANGLES, 0, 3);
  }

  private executePipeline(recipe: EditRecipe, targetFbo: FboTarget, ignoreCrop = false): void {
    const gl = this.gl;
    const fA = this.fboA!;
    const fB = this.fboB!;
    const fC = this.fboC!;
    const w = fA.width;
    const h = fA.height;
    const srcAspect = this.sourceWidth / Math.max(this.sourceHeight, 1);
    const outAspect = w / Math.max(h, 1);
    const crop = ignoreCrop ? { x: 0, y: 0, width: 1, height: 1 } : recipe.geometry.crop;
    const angleRad = (recipe.geometry.angle * Math.PI) / 180;

    gl.bindVertexArray(this.emptyVao);

    // ---- Pass 1: Stages 1..4 -> fA ----
    gl.bindFramebuffer(gl.FRAMEBUFFER, fA.fbo);
    gl.viewport(0, 0, w, h);
    gl.useProgram(this.progPass1);
    gl.activeTexture(gl.TEXTURE0);
    gl.bindTexture(gl.TEXTURE_2D, this.sourceTex);
    gl.uniform1i(gl.getUniformLocation(this.progPass1, "u_source"), 0);
    gl.uniform4f(
      gl.getUniformLocation(this.progPass1, "u_crop"),
      crop.x,
      crop.y,
      crop.width,
      crop.height,
    );
    gl.uniform1f(gl.getUniformLocation(this.progPass1, "u_angle_rad"), angleRad);
    gl.uniform1i(gl.getUniformLocation(this.progPass1, "u_rot90"), recipe.geometry.rotate_90);
    gl.uniform2f(
      gl.getUniformLocation(this.progPass1, "u_flip_hv"),
      recipe.geometry.flip_h ? 1.0 : 0.0,
      recipe.geometry.flip_v ? 1.0 : 0.0,
    );
    gl.uniform1f(gl.getUniformLocation(this.progPass1, "u_src_aspect"), srcAspect);
    gl.uniform1f(gl.getUniformLocation(this.progPass1, "u_temp"), recipe.wb.temp);
    gl.uniform1f(gl.getUniformLocation(this.progPass1, "u_tint"), recipe.wb.tint);
    gl.uniform1f(gl.getUniformLocation(this.progPass1, "u_exposure"), recipe.tone.exposure);
    gl.uniform1f(gl.getUniformLocation(this.progPass1, "u_contrast"), recipe.tone.contrast);
    gl.uniform1f(gl.getUniformLocation(this.progPass1, "u_highlights"), recipe.tone.highlights);
    gl.uniform1f(gl.getUniformLocation(this.progPass1, "u_shadows"), recipe.tone.shadows);
    gl.uniform1f(gl.getUniformLocation(this.progPass1, "u_whites"), recipe.tone.whites);
    gl.uniform1f(gl.getUniformLocation(this.progPass1, "u_blacks"), recipe.tone.blacks);
    gl.drawArrays(gl.TRIANGLES, 0, 3);

    // ---- Pass 2: Fixed 256px Pyramid (Stage 5) ----
    if (Math.abs(recipe.presence.clarity) > 1e-4 || Math.abs(recipe.presence.dehaze) > 1e-4) {
      this.runPyramidBlur(fA);
    }

    // ---- Pass 3: Stages 5..9 -> fB ----
    const hasCurve = this.ensureCurveTexture(recipe);
    const hslFlat = new Float32Array(24);
    const bandKeys = [
      "red",
      "orange",
      "yellow",
      "green",
      "aqua",
      "blue",
      "purple",
      "magenta",
    ] as const;
    let hasHsl = false;
    for (let i = 0; i < 8; i++) {
      const b = recipe.hsl[bandKeys[i]];
      hslFlat[i * 3] = b.h;
      hslFlat[i * 3 + 1] = b.s;
      hslFlat[i * 3 + 2] = b.l;
      if (Math.abs(b.h) > 1e-4 || Math.abs(b.s) > 1e-4 || Math.abs(b.l) > 1e-4) hasHsl = true;
    }

    gl.bindFramebuffer(gl.FRAMEBUFFER, fB.fbo);
    gl.viewport(0, 0, w, h);
    gl.useProgram(this.progPass3);
    gl.activeTexture(gl.TEXTURE0);
    gl.bindTexture(gl.TEXTURE_2D, fA.tex);
    gl.uniform1i(gl.getUniformLocation(this.progPass3, "u_tex"), 0);
    gl.activeTexture(gl.TEXTURE1);
    gl.bindTexture(gl.TEXTURE_2D, this.pyrA!.tex);
    gl.uniform1i(gl.getUniformLocation(this.progPass3, "u_low_tex"), 1);
    gl.activeTexture(gl.TEXTURE2);
    gl.bindTexture(gl.TEXTURE_2D, this.curveTex);
    gl.uniform1i(gl.getUniformLocation(this.progPass3, "u_curve_tex"), 2);

    gl.uniform1f(gl.getUniformLocation(this.progPass3, "u_dehaze"), recipe.presence.dehaze);
    gl.uniform1f(gl.getUniformLocation(this.progPass3, "u_clarity"), recipe.presence.clarity);
    gl.uniform1i(gl.getUniformLocation(this.progPass3, "u_has_curve"), hasCurve ? 1 : 0);

    gl.uniform3f(
      gl.getUniformLocation(this.progPass3, "u_cg_sh"),
      recipe.color_grading.shadows.hue,
      recipe.color_grading.shadows.sat,
      recipe.color_grading.shadows.luma,
    );
    gl.uniform3f(
      gl.getUniformLocation(this.progPass3, "u_cg_mid"),
      recipe.color_grading.midtones.hue,
      recipe.color_grading.midtones.sat,
      recipe.color_grading.midtones.luma,
    );
    gl.uniform3f(
      gl.getUniformLocation(this.progPass3, "u_cg_hi"),
      recipe.color_grading.highlights.hue,
      recipe.color_grading.highlights.sat,
      recipe.color_grading.highlights.luma,
    );
    gl.uniform1f(gl.getUniformLocation(this.progPass3, "u_cg_balance"), recipe.color_grading.balance);
    gl.uniform1f(
      gl.getUniformLocation(this.progPass3, "u_cg_blending"),
      recipe.color_grading.blending,
    );
    gl.uniform3fv(gl.getUniformLocation(this.progPass3, "u_hsl"), hslFlat);
    gl.uniform1i(gl.getUniformLocation(this.progPass3, "u_has_hsl"), hasHsl ? 1 : 0);
    gl.uniform1f(gl.getUniformLocation(this.progPass3, "u_vibrance"), recipe.color.vibrance);
    gl.uniform1f(gl.getUniformLocation(this.progPass3, "u_saturation"), recipe.color.saturation);
    gl.drawArrays(gl.TRIANGLES, 0, 3);

    // ---- Pass 4: Stage 10 Local Adjustments + Stage 11 3D LUT -> fA ----
    const activeLocals = recipe.local_ops.filter((op) => op.enabled && op.opacity > 0).slice(0, 8);
    if (activeLocals.some((op) => Math.abs(op.adjust.clarity) > 1e-4)) {
      this.runPyramidBlur(fB);
    }

    const lutReady = this.ensureLookTexture(recipe.look.look_id);

    gl.bindFramebuffer(gl.FRAMEBUFFER, fA.fbo);
    gl.viewport(0, 0, w, h);
    gl.useProgram(this.progPass4);

    gl.activeTexture(gl.TEXTURE0);
    gl.bindTexture(gl.TEXTURE_2D, fB.tex);
    gl.uniform1i(gl.getUniformLocation(this.progPass4, "u_tex"), 0);
    gl.activeTexture(gl.TEXTURE1);
    gl.bindTexture(gl.TEXTURE_2D, this.pyrA!.tex);
    gl.uniform1i(gl.getUniformLocation(this.progPass4, "u_low_tex"), 1);
    gl.activeTexture(gl.TEXTURE2);
    gl.bindTexture(gl.TEXTURE_3D, this.lutTex);
    gl.uniform1i(gl.getUniformLocation(this.progPass4, "u_lut_tex"), 2);

    const maskPresent = new Int32Array(7);
    for (let i = 0; i < REGION_KINDS.length; i++) {
      const kind = REGION_KINDS[i];
      const tex = this.maskTextures.get(kind);
      gl.activeTexture(gl.TEXTURE3 + i);
      gl.bindTexture(gl.TEXTURE_2D, tex ?? this.dummyMaskTex);
      gl.uniform1i(gl.getUniformLocation(this.progPass4, `u_mask_${i}`), 3 + i);
      maskPresent[i] = tex ? 1 : 0;
    }
    gl.uniform1iv(gl.getUniformLocation(this.progPass4, "u_mask_present"), maskPresent);

    gl.uniform4f(
      gl.getUniformLocation(this.progPass4, "u_crop"),
      crop.x,
      crop.y,
      crop.width,
      crop.height,
    );
    gl.uniform1f(gl.getUniformLocation(this.progPass4, "u_angle_rad"), angleRad);
    gl.uniform1i(gl.getUniformLocation(this.progPass4, "u_rot90"), recipe.geometry.rotate_90);
    gl.uniform2f(
      gl.getUniformLocation(this.progPass4, "u_flip_hv"),
      recipe.geometry.flip_h ? 1.0 : 0.0,
      recipe.geometry.flip_v ? 1.0 : 0.0,
    );
    gl.uniform1f(gl.getUniformLocation(this.progPass4, "u_src_aspect"), srcAspect);
    gl.uniform1f(gl.getUniformLocation(this.progPass4, "u_out_aspect"), outAspect);

    const locMeta = new Float32Array(32);
    const locParamA = new Float32Array(32);
    const locParamB = new Float32Array(32);
    const locAdjA = new Float32Array(32);
    const locAdjB = new Float32Array(32);

    for (let i = 0; i < activeLocals.length; i++) {
      const op = activeLocals[i];
      const o4 = i * 4;
      const t = op.target;
      let kindCode = 0;
      let feather = 0;
      if (t.kind === "region") {
        kindCode = 0;
        feather = t.feather;
        locParamA[o4] = REGION_TO_INDEX[t.region] ?? 0;
        locParamA[o4 + 1] = t.subtract_region ? REGION_TO_INDEX[t.subtract_region] ?? -1 : -1;
      } else if (t.kind === "radial") {
        kindCode = 1;
        feather = t.feather;
        locParamA[o4] = t.cx;
        locParamA[o4 + 1] = t.cy;
        locParamA[o4 + 2] = t.rx;
        locParamA[o4 + 3] = t.ry;
        locParamB[o4] = (t.rotation * Math.PI) / 180;
      } else if (t.kind === "linear") {
        kindCode = 2;
        locParamA[o4] = t.x0;
        locParamA[o4 + 1] = t.y0;
        locParamA[o4 + 2] = t.x1;
        locParamA[o4 + 3] = t.y1;
      } else if (t.kind === "luma_range") {
        kindCode = 3;
        feather = t.feather;
        locParamA[o4] = t.min;
        locParamA[o4 + 1] = t.max;
      } else if (t.kind === "color_range") {
        kindCode = 4;
        feather = t.feather;
        locParamA[o4] = t.hue;
        locParamA[o4 + 1] = t.hue_width;
        locParamA[o4 + 2] = t.min_sat;
      }

      locMeta[o4] = kindCode;
      locMeta[o4 + 1] = op.opacity / 100;
      locMeta[o4 + 2] = op.invert ? 1 : 0;
      locMeta[o4 + 3] = feather;

      locAdjA[o4] = op.adjust.exposure;
      locAdjA[o4 + 1] = op.adjust.contrast;
      locAdjA[o4 + 2] = op.adjust.highlights;
      locAdjA[o4 + 3] = op.adjust.shadows;

      locAdjB[o4] = op.adjust.temp;
      locAdjB[o4 + 1] = op.adjust.tint;
      locAdjB[o4 + 2] = op.adjust.saturation;
      locAdjB[o4 + 3] = op.adjust.clarity;
    }

    gl.uniform1i(gl.getUniformLocation(this.progPass4, "u_local_count"), activeLocals.length);
    gl.uniform4fv(gl.getUniformLocation(this.progPass4, "u_loc_meta"), locMeta);
    gl.uniform4fv(gl.getUniformLocation(this.progPass4, "u_loc_paramA"), locParamA);
    gl.uniform4fv(gl.getUniformLocation(this.progPass4, "u_loc_paramB"), locParamB);
    gl.uniform4fv(gl.getUniformLocation(this.progPass4, "u_loc_adjA"), locAdjA);
    gl.uniform4fv(gl.getUniformLocation(this.progPass4, "u_loc_adjB"), locAdjB);

    gl.uniform1i(gl.getUniformLocation(this.progPass4, "u_lut_active"), lutReady ? 1 : 0);
    gl.uniform1i(gl.getUniformLocation(this.progPass4, "u_lut_size"), this.lutSize);
    gl.uniform1f(gl.getUniformLocation(this.progPass4, "u_lut_strength"), recipe.look.strength);
    gl.uniform3f(
      gl.getUniformLocation(this.progPass4, "u_lut_domain_min"),
      this.lutDomainMin[0],
      this.lutDomainMin[1],
      this.lutDomainMin[2],
    );
    gl.uniform3f(
      gl.getUniformLocation(this.progPass4, "u_lut_domain_max"),
      this.lutDomainMax[0],
      this.lutDomainMax[1],
      this.lutDomainMax[2],
    );
    gl.drawArrays(gl.TRIANGLES, 0, 3);

    // ---- Stage 12a: Dedicated Separable Chroma Denoise + 2-Pass A-Trous Luma Denoise ----
    // Result always ends cleanly in `curFbo` before Stage 12b USM!
    let curFbo = fA;
    const chromaNr = recipe.detail.denoise_chroma / 100;
    if (chromaNr > 1e-4 && w >= 3 && h >= 3) {
      // H pass: curFbo -> fB
      gl.bindFramebuffer(gl.FRAMEBUFFER, fB.fbo);
      gl.viewport(0, 0, w, h);
      gl.useProgram(this.progChromaH);
      gl.activeTexture(gl.TEXTURE0);
      gl.bindTexture(gl.TEXTURE_2D, curFbo.tex);
      gl.uniform1i(gl.getUniformLocation(this.progChromaH, "u_tex"), 0);
      gl.uniform2f(gl.getUniformLocation(this.progChromaH, "u_texel_size"), 1.0 / w, 1.0 / h);
      gl.uniform1f(gl.getUniformLocation(this.progChromaH, "u_strength"), chromaNr);
      gl.drawArrays(gl.TRIANGLES, 0, 3);

      // V pass: (curFbo orig, fB tmp) -> fC
      gl.bindFramebuffer(gl.FRAMEBUFFER, fC.fbo);
      gl.viewport(0, 0, w, h);
      gl.useProgram(this.progChromaV);
      gl.activeTexture(gl.TEXTURE0);
      gl.bindTexture(gl.TEXTURE_2D, curFbo.tex);
      gl.uniform1i(gl.getUniformLocation(this.progChromaV, "u_orig"), 0);
      gl.activeTexture(gl.TEXTURE1);
      gl.bindTexture(gl.TEXTURE_2D, fB.tex);
      gl.uniform1i(gl.getUniformLocation(this.progChromaV, "u_tmp"), 1);
      gl.uniform2f(gl.getUniformLocation(this.progChromaV, "u_texel_size"), 1.0 / w, 1.0 / h);
      gl.uniform1f(gl.getUniformLocation(this.progChromaV, "u_strength"), chromaNr);
      gl.drawArrays(gl.TRIANGLES, 0, 3);
      curFbo = fC;
    }

    const lumaNr = recipe.detail.denoise_luma / 100;
    if (lumaNr > 1e-4 && w >= 3 && h >= 3) {
      // Pass 1 (a-trous step=1): curFbo (fA or fC) -> fB
      gl.bindFramebuffer(gl.FRAMEBUFFER, fB.fbo);
      gl.viewport(0, 0, w, h);
      gl.useProgram(this.progLumaInit);
      gl.activeTexture(gl.TEXTURE0);
      gl.bindTexture(gl.TEXTURE_2D, curFbo.tex);
      gl.uniform1i(gl.getUniformLocation(this.progLumaInit, "u_tex"), 0);
      gl.uniform2f(gl.getUniformLocation(this.progLumaInit, "u_texel_size"), 1.0 / w, 1.0 / h);
      gl.uniform1f(gl.getUniformLocation(this.progLumaInit, "u_strength"), lumaNr);
      gl.drawArrays(gl.TRIANGLES, 0, 3);

      // Pass 2 (a-trous step=2): fB -> fA
      gl.bindFramebuffer(gl.FRAMEBUFFER, fA.fbo);
      gl.viewport(0, 0, w, h);
      gl.useProgram(this.progLumaStep);
      gl.activeTexture(gl.TEXTURE0);
      gl.bindTexture(gl.TEXTURE_2D, fB.tex);
      gl.uniform1i(gl.getUniformLocation(this.progLumaStep, "u_tex"), 0);
      gl.uniform2f(gl.getUniformLocation(this.progLumaStep, "u_texel_size"), 1.0 / w, 1.0 / h);
      gl.uniform1f(gl.getUniformLocation(this.progLumaStep, "u_strength"), lumaNr);
      gl.uniform1f(gl.getUniformLocation(this.progLumaStep, "u_step"), 2.0);
      gl.drawArrays(gl.TRIANGLES, 0, 3);

      // Pass 3 (a-trous step=4): fA -> fB
      gl.bindFramebuffer(gl.FRAMEBUFFER, fB.fbo);
      gl.viewport(0, 0, w, h);
      gl.useProgram(this.progLumaFinal);
      gl.activeTexture(gl.TEXTURE0);
      gl.bindTexture(gl.TEXTURE_2D, fA.tex);
      gl.uniform1i(gl.getUniformLocation(this.progLumaFinal, "u_tex"), 0);
      gl.uniform2f(gl.getUniformLocation(this.progLumaFinal, "u_texel_size"), 1.0 / w, 1.0 / h);
      gl.uniform1f(gl.getUniformLocation(this.progLumaFinal, "u_strength"), lumaNr);
      gl.drawArrays(gl.TRIANGLES, 0, 3);
      curFbo = fB;
    }

    // ---- Pass 5: Stage 12b Post-Denoise USM + Grain + Stage 13 Roll-off + Stage 14 sRGB ----
    gl.bindFramebuffer(gl.FRAMEBUFFER, targetFbo.fbo);
    gl.viewport(0, 0, targetFbo.width, targetFbo.height);
    gl.useProgram(this.progPass5);
    gl.activeTexture(gl.TEXTURE0);
    gl.bindTexture(gl.TEXTURE_2D, curFbo.tex);
    gl.uniform1i(gl.getUniformLocation(this.progPass5, "u_tex"), 0);
    gl.uniform2f(gl.getUniformLocation(this.progPass5, "u_texel_size"), 1.0 / w, 1.0 / h);
    gl.uniform1f(gl.getUniformLocation(this.progPass5, "u_aspect"), outAspect);
    gl.uniform1f(
      gl.getUniformLocation(this.progPass5, "u_sharpness"),
      w >= 3 && h >= 3 ? recipe.detail.sharpness : 0.0,
    );
    gl.uniform1f(
      gl.getUniformLocation(this.progPass5, "u_sharpness_mask"),
      recipe.detail.sharpness_mask,
    );
    gl.uniform1f(gl.getUniformLocation(this.progPass5, "u_grain_amount"), recipe.grain.amount);
    gl.uniform1f(gl.getUniformLocation(this.progPass5, "u_grain_size"), recipe.grain.size);
    gl.uniform1f(
      gl.getUniformLocation(this.progPass5, "u_grain_roughness"),
      recipe.grain.roughness,
    );
    gl.drawArrays(gl.TRIANGLES, 0, 3);
  }

  public render(
    recipe: EditRecipe,
    beforeRecipe: EditRecipe,
    display: DisplayOptions,
    forceTelemetry = false,
  ): HistogramTelemetry | null {
    if (this.disposed || !this.hasSource()) return null;

    const dims = this.computeOutputDims(recipe, display.cropPreviewMode);
    this.ensureWorkFbos(dims.w, dims.h);

    const beforeSig = `${this.assetRevision}:${dims.w}x${dims.h}:${display.cropPreviewMode}:${JSON.stringify(beforeRecipe)}`;
    if (beforeSig !== this.beforeRecipeSignature) {
      this.executePipeline(beforeRecipe, this.beforeFbo!, display.cropPreviewMode);
      this.beforeRecipeSignature = beforeSig;
    }

    this.executePipeline(recipe, this.finalFbo!, display.cropPreviewMode);

    const gl = this.gl;
    const cw = Math.max(1, this.canvas.width);
    const ch = Math.max(1, this.canvas.height);

    gl.bindFramebuffer(gl.FRAMEBUFFER, null);
    gl.viewport(0, 0, cw, ch);
    gl.useProgram(this.progDisplay);

    gl.activeTexture(gl.TEXTURE0);
    gl.bindTexture(gl.TEXTURE_2D, this.finalFbo!.tex);
    gl.uniform1i(gl.getUniformLocation(this.progDisplay, "u_after_tex"), 0);

    gl.activeTexture(gl.TEXTURE1);
    gl.bindTexture(gl.TEXTURE_2D, this.beforeFbo!.tex);
    gl.uniform1i(gl.getUniformLocation(this.progDisplay, "u_before_tex"), 1);

    const overlayTex = display.overlayRegion ? this.maskTextures.get(display.overlayRegion) : null;
    gl.activeTexture(gl.TEXTURE2);
    gl.bindTexture(gl.TEXTURE_2D, overlayTex ?? this.dummyMaskTex);
    gl.uniform1i(gl.getUniformLocation(this.progDisplay, "u_overlay_mask"), 2);
    gl.uniform1i(
      gl.getUniformLocation(this.progDisplay, "u_has_overlay_mask"),
      overlayTex ? 1 : 0,
    );
    gl.uniform1i(gl.getUniformLocation(this.progDisplay, "u_overlay_style"), display.overlayStyle);

    gl.uniform2f(gl.getUniformLocation(this.progDisplay, "u_canvas_size"), cw, ch);
    gl.uniform2f(gl.getUniformLocation(this.progDisplay, "u_img_size"), dims.w, dims.h);
    gl.uniform1f(gl.getUniformLocation(this.progDisplay, "u_zoom"), display.zoom);
    gl.uniform2f(gl.getUniformLocation(this.progDisplay, "u_pan"), display.panX, display.panY);
    gl.uniform3f(
      gl.getUniformLocation(this.progDisplay, "u_stage_bg"),
      display.stageBgRgb[0],
      display.stageBgRgb[1],
      display.stageBgRgb[2],
    );

    const splitInt =
      display.splitMode === "vertical" ? 1 : display.splitMode === "horizontal" ? 2 : 0;
    gl.uniform1i(gl.getUniformLocation(this.progDisplay, "u_split_mode"), splitInt);
    gl.uniform1f(gl.getUniformLocation(this.progDisplay, "u_split_pos"), display.splitPos);
    gl.uniform1i(gl.getUniformLocation(this.progDisplay, "u_split_swap"), display.splitSwap ? 1 : 0);
    gl.uniform1i(
      gl.getUniformLocation(this.progDisplay, "u_show_original"),
      display.showOriginalHold ? 1 : 0,
    );
    gl.uniform1i(
      gl.getUniformLocation(this.progDisplay, "u_show_zebra"),
      display.showZebra ? 1 : 0,
    );

    const crop = display.cropPreviewMode
      ? { x: 0, y: 0, width: 1, height: 1 }
      : recipe.geometry.crop;
    gl.uniform4f(
      gl.getUniformLocation(this.progDisplay, "u_crop"),
      crop.x,
      crop.y,
      crop.width,
      crop.height,
    );
    gl.uniform1f(
      gl.getUniformLocation(this.progDisplay, "u_angle_rad"),
      (recipe.geometry.angle * Math.PI) / 180,
    );
    gl.uniform1i(gl.getUniformLocation(this.progDisplay, "u_rot90"), recipe.geometry.rotate_90);
    gl.uniform2f(
      gl.getUniformLocation(this.progDisplay, "u_flip_hv"),
      recipe.geometry.flip_h ? 1.0 : 0.0,
      recipe.geometry.flip_v ? 1.0 : 0.0,
    );
    gl.uniform1f(
      gl.getUniformLocation(this.progDisplay, "u_src_aspect"),
      this.sourceWidth / Math.max(this.sourceHeight, 1),
    );
    gl.drawArrays(gl.TRIANGLES, 0, 3);

    const now = performance.now();
    if (forceTelemetry || now - this.lastTelemetryTime >= 65) {
      this.lastTelemetryTime = now;
      return this.computeTelemetry();
    }
    return null;
  }

  public renderMultiUp(
    recipes: readonly EditRecipe[],
    stageBgRgb: [number, number, number],
  ): void {
    if (this.disposed || !this.hasSource() || recipes.length === 0) return;
    const gl = this.gl;
    const cw = Math.max(1, this.canvas.width);
    const ch = Math.max(1, this.canvas.height);
    const count = Math.min(recipes.length, 3);

    gl.bindFramebuffer(gl.FRAMEBUFFER, null);
    gl.viewport(0, 0, cw, ch);
    gl.clearColor(stageBgRgb[0], stageBgRgb[1], stageBgRgb[2], 1.0);
    gl.clear(gl.COLOR_BUFFER_BIT);

    const tileW = Math.floor(cw / count);
    for (let i = 0; i < count; i++) {
      const r = recipes[i];
      const dims = this.computeOutputDims(r, false);
      this.ensureWorkFbos(dims.w, dims.h);
      this.executePipeline(r, this.finalFbo!, false);

      gl.bindFramebuffer(gl.FRAMEBUFFER, null);
      const x0 = i * tileW;
      const w = i === count - 1 ? cw - x0 : tileW;
      gl.viewport(x0, 0, w, ch);
      gl.useProgram(this.progDisplay);

      gl.activeTexture(gl.TEXTURE0);
      gl.bindTexture(gl.TEXTURE_2D, this.finalFbo!.tex);
      gl.uniform1i(gl.getUniformLocation(this.progDisplay, "u_after_tex"), 0);
      gl.activeTexture(gl.TEXTURE1);
      gl.bindTexture(gl.TEXTURE_2D, this.finalFbo!.tex);
      gl.uniform1i(gl.getUniformLocation(this.progDisplay, "u_before_tex"), 1);
      gl.activeTexture(gl.TEXTURE2);
      gl.bindTexture(gl.TEXTURE_2D, this.dummyMaskTex);
      gl.uniform1i(gl.getUniformLocation(this.progDisplay, "u_overlay_mask"), 2);
      gl.uniform1i(gl.getUniformLocation(this.progDisplay, "u_has_overlay_mask"), 0);
      gl.uniform1i(gl.getUniformLocation(this.progDisplay, "u_overlay_style"), 0);
      gl.uniform2f(gl.getUniformLocation(this.progDisplay, "u_canvas_size"), w, ch);
      gl.uniform2f(gl.getUniformLocation(this.progDisplay, "u_img_size"), dims.w, dims.h);
      gl.uniform1f(gl.getUniformLocation(this.progDisplay, "u_zoom"), 1.0);
      gl.uniform2f(gl.getUniformLocation(this.progDisplay, "u_pan"), 0.0, 0.0);
      gl.uniform3f(
        gl.getUniformLocation(this.progDisplay, "u_stage_bg"),
        stageBgRgb[0],
        stageBgRgb[1],
        stageBgRgb[2],
      );
      gl.uniform1i(gl.getUniformLocation(this.progDisplay, "u_split_mode"), 0);
      gl.uniform1i(gl.getUniformLocation(this.progDisplay, "u_show_original"), 0);
      gl.uniform1i(gl.getUniformLocation(this.progDisplay, "u_show_zebra"), 0);
      gl.drawArrays(gl.TRIANGLES, 0, 3);
    }
  }

  /**
   * Single-context offscreen blit with aspect-ratio-preserving center cover crop
   * (portrait photos never stretch inside landscape Variant cards!).
   */
  public renderThumbnailTo2DCanvas(
    recipe: EditRecipe,
    targetCanvas: HTMLCanvasElement,
    width = 240,
    height = 160,
    coverCrop = true,
  ): void {
    if (this.disposed || !this.hasSource()) return;
    const gl = this.gl;

    const dims = this.computeOutputDims(recipe, false);
    this.ensureWorkFbos(dims.w, dims.h);
    this.executePipeline(recipe, this.finalFbo!, false);

    const thumbFbo = this.createFbo(width, height, false);
    gl.bindFramebuffer(gl.FRAMEBUFFER, thumbFbo.fbo);
    gl.viewport(0, 0, width, height);
    if (coverCrop) {
      gl.useProgram(this.progCoverBlit);
      gl.activeTexture(gl.TEXTURE0);
      gl.bindTexture(gl.TEXTURE_2D, this.finalFbo!.tex);
      gl.uniform1i(gl.getUniformLocation(this.progCoverBlit, "u_tex"), 0);
      gl.uniform1f(
        gl.getUniformLocation(this.progCoverBlit, "u_src_aspect"),
        dims.w / Math.max(dims.h, 1),
      );
      gl.uniform1f(
        gl.getUniformLocation(this.progCoverBlit, "u_dst_aspect"),
        width / Math.max(height, 1),
      );
    } else {
      gl.useProgram(this.progBlit);
      gl.activeTexture(gl.TEXTURE0);
      gl.bindTexture(gl.TEXTURE_2D, this.finalFbo!.tex);
      gl.uniform1i(gl.getUniformLocation(this.progBlit, "u_tex"), 0);
    }
    gl.drawArrays(gl.TRIANGLES, 0, 3);

    const pixels = new Uint8Array(width * height * 4);
    gl.readPixels(0, 0, width, height, gl.RGBA, gl.UNSIGNED_BYTE, pixels);
    gl.bindFramebuffer(gl.FRAMEBUFFER, null);
    this.destroyFbo(thumbFbo);

    targetCanvas.width = width;
    targetCanvas.height = height;
    const ctx = targetCanvas.getContext("2d");
    if (!ctx) return;
    const imgData = ctx.createImageData(width, height);
    const rowBytes = width * 4;
    for (let y = 0; y < height; y++) {
      const srcOff = (height - 1 - y) * rowBytes;
      const dstOff = y * rowBytes;
      imgData.data.set(pixels.subarray(srcOff, srcOff + rowBytes), dstOff);
    }
    ctx.putImageData(imgData, 0, 0);
  }

  public async exportToBlob(
    recipe: EditRecipe,
    format: "jpeg" | "png",
    quality = 0.94,
    maxEdge?: number,
  ): Promise<Blob> {
    if (this.disposed || !this.hasSource()) {
      throw new Error("当前没有可导出的照片");
    }
    if (this.capabilities.degraded) {
      throw new Error(
        "当前 GPU 缺少可用的浮点渲染缓冲（已降级为 8-bit 预览），已阻止本地光栅导出以防止色带失真；请连接服务端导出全精度成片。",
      );
    }
    const dims = this.computeOutputDims(recipe, false);
    let outW = dims.w;
    let outH = dims.h;
    if (maxEdge && Math.max(outW, outH) > maxEdge) {
      const s = maxEdge / Math.max(outW, outH);
      outW = Math.max(1, Math.round(outW * s));
      outH = Math.max(1, Math.round(outH * s));
    }

    const canvas = document.createElement("canvas");
    this.renderThumbnailTo2DCanvas(recipe, canvas, outW, outH, false);
    const mime = format === "png" ? "image/png" : "image/jpeg";
    return await new Promise<Blob>((resolve, reject) => {
      canvas.toBlob(
        (blob) => (blob ? resolve(blob) : reject(new Error("浏览器编码导出失败"))),
        mime,
        quality,
      );
    });
  }

  private computeTelemetry(): HistogramTelemetry {
    const gl = this.gl;
    const hFbo = this.histFbo!;
    gl.bindFramebuffer(gl.FRAMEBUFFER, hFbo.fbo);
    gl.viewport(0, 0, 128, 128);
    gl.useProgram(this.progBlit);
    gl.activeTexture(gl.TEXTURE0);
    gl.bindTexture(gl.TEXTURE_2D, this.finalFbo!.tex);
    gl.uniform1i(gl.getUniformLocation(this.progBlit, "u_tex"), 0);
    gl.drawArrays(gl.TRIANGLES, 0, 3);
    gl.readPixels(0, 0, 128, 128, gl.RGBA, gl.UNSIGNED_BYTE, this.histBuf);
    gl.bindFramebuffer(gl.FRAMEBUFFER, null);

    const r = new Uint32Array(256);
    const g = new Uint32Array(256);
    const b = new Uint32Array(256);
    const luma = new Uint32Array(256);
    const total = 128 * 128;
    let hiClip = 0;
    let shCrush = 0;

    for (let i = 0; i < total; i++) {
      const o = i * 4;
      const rv = this.histBuf[o];
      const gv = this.histBuf[o + 1];
      const bv = this.histBuf[o + 2];
      const y = Math.min(255, Math.round(0.2126 * rv + 0.7152 * gv + 0.0722 * bv));
      r[rv]++;
      g[gv]++;
      b[bv]++;
      luma[y]++;
      if (rv >= 253 || gv >= 253 || bv >= 253) hiClip++;
      if (y < 5) shCrush++;
    }

    let maxBin = 1;
    for (let i = 1; i < 255; i++) {
      if (r[i] > maxBin) maxBin = r[i];
      if (g[i] > maxBin) maxBin = g[i];
      if (b[i] > maxBin) maxBin = b[i];
      if (luma[i] > maxBin) maxBin = luma[i];
    }

    return {
      r,
      g,
      b,
      luma,
      maxBin,
      highlightClipPct: (hiClip / total) * 100,
      shadowCrushPct: (shCrush / total) * 100,
    };
  }

  public dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    const gl = this.gl;
    this.destroyFbo(this.fboA);
    this.destroyFbo(this.fboB);
    this.destroyFbo(this.fboC);
    this.destroyFbo(this.finalFbo);
    this.destroyFbo(this.beforeFbo);
    this.destroyFbo(this.pyrA);
    this.destroyFbo(this.pyrB);
    this.destroyFbo(this.histFbo);
    if (this.sourceTex) gl.deleteTexture(this.sourceTex);
    gl.deleteTexture(this.curveTex);
    gl.deleteTexture(this.lutTex);
    gl.deleteTexture(this.dummyMaskTex);
    this.clearRegionMasks();
    gl.deleteVertexArray(this.emptyVao);
    gl.deleteProgram(this.progPass1);
    gl.deleteProgram(this.progPyrResample);
    gl.deleteProgram(this.progBlur);
    gl.deleteProgram(this.progPass3);
    gl.deleteProgram(this.progPass4);
    gl.deleteProgram(this.progChromaH);
    gl.deleteProgram(this.progChromaV);
    gl.deleteProgram(this.progLumaInit);
    gl.deleteProgram(this.progLumaStep);
    gl.deleteProgram(this.progLumaFinal);
    gl.deleteProgram(this.progPass5);
    gl.deleteProgram(this.progDisplay);
    gl.deleteProgram(this.progBlit);
    gl.deleteProgram(this.progCoverBlit);
  }
}
