# Kroma 跨端共享契约（`CONTRACTS.md` · v1.1）

本文件是 `engine/`（Rust）、`server/`（Go）与 `web/`（SolidJS + WebGL2）三端的唯一权威接口与数学契约，任何一方不得私自改名或偏离公式。

---

## 一、`EditRecipe` v2 权威 JSON Schema

所有字段省略时均取默认值（identity）；序列化稀疏输出非默认字段：

```json
{
  "version": 2,
  "geometry": {
    "crop": { "x": 0.0, "y": 0.0, "width": 1.0, "height": 1.0 },
    "angle": 0.0,
    "rotate_90": 0,
    "flip_h": false,
    "flip_v": false,
    "aspect_preset": null
  },
  "wb": {
    "mode": "as_shot",
    "temp": 5500.0,
    "tint": 0.0
  },
  "tone": {
    "exposure": 0.0,
    "contrast": 0.0,
    "highlights": 0.0,
    "shadows": 0.0,
    "whites": 0.0,
    "blacks": 0.0
  },
  "presence": {
    "dehaze": 0.0,
    "clarity": 0.0
  },
  "curve": {
    "rgb": [],
    "red": [],
    "green": [],
    "blue": []
  },
  "color_grading": {
    "shadows":    { "hue": 0.0, "sat": 0.0, "luma": 0.0 },
    "midtones":   { "hue": 0.0, "sat": 0.0, "luma": 0.0 },
    "highlights": { "hue": 0.0, "sat": 0.0, "luma": 0.0 },
    "balance": 0.0,
    "blending": 50.0
  },
  "hsl": {
    "red":     { "h": 0.0, "s": 0.0, "l": 0.0 },
    "orange":  { "h": 0.0, "s": 0.0, "l": 0.0 },
    "yellow":  { "h": 0.0, "s": 0.0, "l": 0.0 },
    "green":   { "h": 0.0, "s": 0.0, "l": 0.0 },
    "aqua":    { "h": 0.0, "s": 0.0, "l": 0.0 },
    "blue":    { "h": 0.0, "s": 0.0, "l": 0.0 },
    "purple":  { "h": 0.0, "s": 0.0, "l": 0.0 },
    "magenta": { "h": 0.0, "s": 0.0, "l": 0.0 }
  },
  "color": {
    "vibrance": 0.0,
    "saturation": 0.0
  },
  "local_ops": [
    {
      "id": "loc_1",
      "name": "天空压暗",
      "enabled": true,
      "opacity": 100.0,
      "invert": false,
      "target": {
        "kind": "region",
        "region": "sky",
        "subtract_region": null,
        "feather": 0.2
      },
      "adjust": {
        "exposure": 0.0,
        "contrast": 0.0,
        "highlights": 0.0,
        "shadows": 0.0,
        "temp": 0.0,
        "tint": 0.0,
        "saturation": 0.0,
        "clarity": 0.0
      }
    }
  ],
  "look": {
    "look_id": null,
    "strength": 100.0
  },
  "detail": {
    "sharpness": 0.0,
    "sharpness_mask": 0.0,
    "denoise_luma": 0.0,
    "denoise_chroma": 0.0
  },
  "grain": {
    "amount": 0.0,
    "size": 25.0,
    "roughness": 50.0
  }
}
```

### 字段取值范围与 `local_ops.target` 枚举
- `wb`: `temp ∈ [2000, 20000]`（参考中立 `5500`）, `tint ∈ [-150, 150]`
- `tone`: `exposure ∈ [-5, 5]` EV；其余 `∈ [-100, 100]`
- `presence`: `dehaze ∈ [-100, 100]`, `clarity ∈ [-100, 100]`
- `curve`: 每通道 `0` 或 `2..=16` 个 `[x, y]` 控制点，均在 `[0, 1]` 且 `x` 严格递增
- `color_grading`: `hue ∈ [0, 360)`, `sat ∈ [0, 100]`, `luma ∈ [-100, 100]`, `balance ∈ [-100, 100]`, `blending ∈ [0, 100]`
- `hsl`: 各通道 `h, s, l ∈ [-100, 100]`
- `color`: `vibrance, saturation ∈ [-100, 100]`
- `local_ops`: 最多 `8` 层；`target.kind` 支持：
  - `"region"`: `region ∈ { "sky", "skin", "subject", "foliage", "background", "highlights_zone", "shadows_zone" }`，可选 `subtract_region`（如 `subject` 减 `skin`），`feather ∈ [0, 1]`
  - `"radial"`: `cx, cy ∈ [-0.5, 1.5]`, `rx, ry ∈ [0.01, 2.0]`, `rotation ∈ [-180, 180]`, `feather ∈ [0, 100]`
  - `"linear"`: `x0, y0, x1, y1 ∈ [-1, 2]`
  - `"luma_range"`: `min, max ∈ [0, 1]`, `feather ∈ [0, 0.5]`
  - `"color_range"`: `hue ∈ [0, 360)`, `hue_width ∈ [5, 180]`, `min_sat ∈ [0, 1]`, `feather ∈ [0, 1]`
- `local_ops[].adjust`: `exposure ∈ [-4, 4]`, 其余 `∈ [-100, 100]`
- `look`: `look_id: Option<string>`（内置 Look ID 或 `custom:<id>`）, `strength ∈ [0, 100]`
- `detail`: 全在 `[0, 100]`
- `grain`: `amount ∈ [0, 100]`, `size ∈ [10, 100]`, `roughness ∈ [0, 100]`

---

## 二、14 阶双端同构精确公式（Rust CPU ↔ WebGL2 GLSL 共享）

所有常量与公式严格一致，以确保 $\Delta E_{00}$ 均值 `< 1.0`：

1. **sRGB EOTF / OETF**：标准 IEC 61966-2-1 分段公式（阈值 `0.04045` / `0.0031308`，对 `x > 1.0` OETF 保持 `1.055 * pow(x, 1/2.4) - 0.055` 或仅在需要索引时按亮度比压缩，绝不提前丢色相）。
2. **Stage 3 WB + Exposure**：
   - `warm = clamp((1e6/5500 - 1e6/temp) / 140.0, -1.35, 1.35)`，`tn = clamp(tint/150.0, -1.0, 1.0)`；
   - `g_raw = (2^(warm*0.52 + tn*0.22), 2^(-tn*0.34), 2^(-warm*0.58 + tn*0.22))`，按 `luma709(g_raw)` 归一化；
   - 乘 `2^exposure`。
3. **Stage 4 Global Tone**：
   - 感知亮度 `y = max(luma709(c), 0.0)`，`p = pow(clamp(y, 0.0, 2.0), 0.45)`；
   - `hl_w = smoothstep(0.45, 0.92, p)`，`sh_w = 1.0 - smoothstep(0.08, 0.55, p)`，`wh_w = smoothstep(0.72, 1.0, p)`，`bl_w = 1.0 - smoothstep(0.0, 0.28, p)`；
   - 增益因子：`ev_adj = (highlights/100)*0.85*hl_w + (shadows/100)*0.95*sh_w + (whites/100)*0.55*wh_w + (blacks/100)*0.45*bl_w`，乘 `2^ev_adj`；
   - Contrast（以线性中灰 `0.18` 为支点）：`k = 1.0 + (contrast/100)*0.55`，`c = 0.18 * pow(max(c / 0.18, 0.0), k)`（安全下限防负值）。
4. **Stage 5 Presence（固定 256px 金字塔低频场 `low_rgb`）**：
   - `dehaze`（`d = dehaze/100`）：基于 `low_rgb` 的局部最小通道 `m_low = min(low_r, low_g, low_b)` 估计局部雾度 `veil = clamp(m_low * 0.85, 0.0, 0.65)`；`t = max(1.0 - d * veil * 0.72, 0.35)`，`c = max((c - veil * d * 0.42) / t, 0.0)`，并按 `1 + d * 0.14` 微调 OKLab 色度；
   - `clarity`（`cl = clarity/100`）：中灰包络 `mid_w = 4.0 * lp * (1.0 - lp)`（`lp = clamp(pow(max(luma709(c),0), 0.45), 0, 1)`），`detail_l = luma709(c) - luma709(low_rgb)`，按 `1.0 + cl * 0.55 * mid_w * clamp(detail_l / max(luma709(c), 0.04), -0.8, 0.8)` 调制线性亮度（保持色度稳定）。
5. **Stage 6 Tone Curve**：
   - 逐通道转 `u = srgb_oetf_ext(c)`（`u <= 1.0` 查 256 项 Fritsch-Carlson 线性插值 LUT，`u > 1.0` 按末端斜率 `slope = (lut[255]-lut[251])/(4/255)` 线性外推），先过 Master RGB 再过 R/G/B，然后转回线性光。
6. **Stage 7 3-Way Color Grading**：
   - `p = clamp(pow(max(luma709(c), 0.0), 0.45), 0.0, 1.0)`；
   - 偏移分界 `bal = (balance / 100.0) * 0.25`，平滑宽 `bw = 0.18 + (blending / 100.0) * 0.32`；
   - 权重：`w_sh = 1.0 - smoothstep(0.15 + bal - bw*0.5, 0.50 + bal + bw*0.5, p)`，`w_hi = smoothstep(0.50 + bal - bw*0.5, 0.85 + bal + bw*0.5, p)`，`w_mid = clamp(1.0 - w_sh - w_hi, 0.0, 1.0)`；
   - 每个色轮 `(hue_deg, sat, luma)` 转零和色度偏置向量 `tint_vec = ok_hue_unit_rgb(hue_deg) * (sat/100.0) * 0.22` + 亮度倍率 `2^(luma/100 * 0.35)`，在当前线性光加权叠加并保持非负。
7. **Stage 8 8-Band OKLab HSL** & **Stage 9 Vibrance / Saturation**：
   - 沿用经 Lumen 实战验证的感知 gamma-2.2 色相分带 + 中性灰 `chromaGate` + OKLab 旋转/缩放/明度 + 保色域投影；GLSL 立方根强制 `sign(x) * pow(max(abs(x), 0.0), 1.0/3.0)`。
8. **Stage 10 Local Adjustments（在 3D LUT 之前）**：
   - 语义区域层使用 `uv_src = inv_geometry(uv_out)` 采样对应单通道 `R8` 遮罩（越界为 `0.0`），若有 `subtract_region` 则 `alpha = clamp(a1 - a2, 0, 1)`；
   - 参数光效在宽高比校正 `uv_out` 评估；乘 `opacity / 100.0`；
   - 局部微调按 `mix(c, graded_local_c, alpha)` 平滑混合，其中局部 `clarity` 直接复用 Stage 5/进入本阶前的单次低频缓冲。
9. **Stage 11 3D LUT Creative Look**：
   - 内置及自定义 `.cube` 均为 `17³` 或 `33³` `srgb` 域网格；
   - 先求 `peak = max(max(c.r, c.g), max(c.b, 1.0))` 保留 HDR 比例 `c_norm = c / peak`，转 `srgb_oetf(c_norm)`，执行 **严格相同的 6 单纯形四面体插值（Tetrahedral Interpolation）**，转回线性光再乘 `peak`，按 `strength / 100.0` 与原线性帧 `mix`。
10. **Stage 12 Detail & Organic Film Grain**：
    - USM 锐化（3×3 高斯差值 + 边缘阈值掩码）；
    - PCG32 `u32/uint` 整数位哈希：在裁切后左上角 UV 乘虚拟网格 `grid = 2048.0 / max(size * 0.08, 1.0)` 上对 4 个整数格点做双线性值噪声（叠加 `roughness` 控制的二阶高频八度），乘中灰钟形包络 `4 * p * (1 - p)` 与 `amount / 100.0 * 0.14` 线性微调。
11. **Stage 13 Soft Highlight Roll-off**：`[0.985, 1.015] -> [0.985, 1.0]` $C^1$ 软肩。
12. **Stage 14 Gamut Encode**：线性 Rec.709 转目标色域（`sRGB` / `Display P3` / `Adobe RGB`）编码并写 ICC v2.1。

---

## 三、Go ↔ Rust `kroma-engine --worker` NDJSON JSON-RPC 协议

每行一条 UTF-8 JSON（硬上限 `2 MB`），**严禁传输图像 Base64**（一律传本地隔离临时路径）：

请求：`{"id": 1, "method": "<method>", "params": { ... }}`
成功：`{"id": 1, "ok": true, "result": { ... }}`
失败：`{"id": 1, "ok": false, "error": {"code": "E_INVALID|E_LIMIT|E_DECODE|E_IO|E_INTERNAL", "message": "..."}}`

| Method | 泳道 | 输入核心字段 | 返回核心字段 |
| :--- | :--- | :--- | :--- |
| `ping` | both | `{}` | `{"version":"0.1.0","looks_count":10}` |
| `prepare_asset` | heavy | `src_path`, `work_out_path` (2048px 4:4:4 Q95), `thumb_out_path` (512px), `ai_proxy_out_path` (1024px) | `width`, `height`, `work_width`, `work_height`, `color_space`, `exif`, `analysis` |
| `extract_regions` | heavy | `work_path`, `masks_dir` (输出 `sky.png` 等 512px R8 PNG) | `regions: [{id, area_pct, confidence, mean_luma, clip_pct, hue_deg, chroma, wb_bias, mask_path}]` |
| `analyze` | fast | `image_path`, `exif?` | `analysis`（全局 OKLab 分位、溢出率、噪点、夜景、肤色比、自动白平衡/调平估计） |
| `solve_baseline` | fast | `image_path`, `exif?`, `style`, `strength` | `recipe`, `applied_actions`, `analysis` |
| `list_looks` | fast | `{}` | `looks: [{id, name, category, mood_tags, description, is_monochrome, lut_size}]` |
| `export_look_texture` | fast | `look_id`, `custom_cube_path?`, `out_bin_path` | `size` (17/33), `format: "rgba32f_flat"`（供前端直接上传 3D LUT 纹理） |
| `extract_style_ref` | fast | `ref_image_path` | `signature`（黑场抬升、三区色偏、主色相、对比度、近似 Look IDs） |
| `fit_reference_transfer` | fast | `work_path`, `masks_dir?`, `ref_image_path`, `strength`, `protect_skin` | `recipe`, `signature`, `critic` |
| `render_sandbox` | fast | `work_path`, `masks_dir?`, `recipe`, `custom_lut_path?`, `out_path`, `compare_mode: "none"|"before_after"|"triptych"`, `ref_path?`, `max_edge`, `exemptions?`, `exif?` | `width`, `height`, `critic`（v2 完整分项）, `region_after_stats`, `render_ms` |
| `render_export` | heavy | `src_path`, `masks_dir?`, `recipe`, `custom_lut_path?`, `out_path`, `format: "jpeg"|"png"`, `quality`, `max_edge?`, `color_space`, `preserve_exif` | `width`, `height`, `bytes`, `render_ms` |
| `export_xmp` | fast | `recipe`, `out_path` | `mapped_sections[]`, `unmapped_notes[]` |
| `export_cube` | fast | `recipe`, `custom_lut_path?`, `size` (33), `title`, `out_path` | `size`, `bytes` |
| `cluster_batch` | fast | `items: [{asset_id, thumb_path, exif?}]`, `max_clusters?` | `clusters: [{cluster_id, anchor_asset_id, asset_ids[], ev_std, cct_std, label}]` |
| `propagate_anchor` | heavy | `anchor_work_path`, `anchor_recipe`, `targets: [{asset_id, work_path, masks_dir?, out_preview_path}]`, `adapt_exposure`, `adapt_wb`, `rebind_regions` | `results: [{asset_id, recipe, critic, deviation_score, delta_ev, delta_cct, is_outlier}]`, `skipped_geometric_shapes: bool` |
| `render_contact_sheet` | fast | `items: [{index, label, image_path}]` (≤ 9), `tile_size` (512), `out_path` | `width`, `height`, `count` |

---

## 四、内置精选 10 套 3D LUT Look 目录（`list_looks`）

1. `fuji_classic_chrome` — 富士经典正片：克制低饱和、青绿偏移、微硬暗部、杂志纪实感
2. `fuji_classic_neg` — 富士经典负片：高反差街拍、暗部偏青绿、高光微暖、浓郁红橙
3. `kodak_portra_400` — 柯达 Portra 400：细腻通透肤色、柔和暖高光、轻抬黑场、胶片人像经典
4. `kodak_gold_200` — 柯达金 200：暖金日光氛围、复古琥珀中调、轻松旅拍生活感
5. `japanese_airy` — 日系空气清透：高明度低对比、轻微青白高光、通透肤色、轻盈呼吸感
6. `cinematic_teal_orange` — 电影青橙：暗部青蓝沉稳、高光与肤色暖橘分离、院线层次
7. `nordic_muted` — 北欧极简低饱：退饱和冷灰中性调、克制青松绿、高级建筑/静物
8. `editorial_clean` — 商业杂志净透：精准白平衡、高微观反差、纯净高光、电商/时尚通用
9. `moody_emerald` — 深邃森系暗调：压暗绿叶偏墨绿、低明度厚重阴影、情绪风光/林间
10. `leica_monochrome` — 徕卡高反差黑白（`is_monochrome: true`）：银盐质感黑白转换、厚重黑场、高光细腻层次
