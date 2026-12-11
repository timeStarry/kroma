# Kroma 基准评测与双端对拍报告（`BENCHMARK.md`）

本文档汇总 Kroma 在真实 20.7MP 相机原片（Nikon Z 30, `5568×3712`）上的两类核心量化实测结果：

1. **双端像素级渲染同构对拍**：零补丁原版 Headless Chrome WebGL2 vs Rust `f32` CPU（18 项覆盖全部 14 阶管线与 10 套内置 17³ Look）；
2. **真实多模态 VLM 调色消融基准**：`Group A (Naive VLM)` vs `Group B (Kroma Harness v1.1)`，使用独立异构多模态裁判执行随机左右置换盲评。

所有原始数据与渲染对比联系表留存于工作区隔离产物目录（不入业务仓）：
- 评测报告：`d:\Project\.artifacts\kroma-bench\final_report.json` / `final_report.md`
- 6 组 A/B 对比渲染图与联系表：`d:\Project\.artifacts\kroma-bench\final-renders\`
- 双端 CIEDE2000 原始报告：`d:\Project\.artifacts\kroma-qa\parity_r2_results.json`
- 全栈 E2E 与攻防回归报告：`d:\Project\.artifacts\kroma-qa\e2e_r2_results.json`

---

## 一、双端渲染同构基准（Rust `f32` CPU vs Headless Chrome WebGL2）

### 1.1 测试条件（实测）
- **浏览器**：Google Chrome Headless（ANGLE / Vulkan 1.3 SwiftShader，`RGBA16F` + `EXT_color_buffer_float` + `OES_texture_float_linear`，零降级模式）
- **样本**：真实 20.7MP 摄影原片降采样至 `640×427`（及几何旋转裁切 `359×538`）
- **验收门禁**：Mean $\Delta E_{00} < 1.0$ 且 P99 $\Delta E_{00} < 2.5$（零补丁原版生产构建产物）

### 1.2 10 套内置 OKLab 17³ Look 查表精度（Rust vs WebGL2 离线内置表）

| Look ID | 3D 网格 | Mean Abs sRGB 误差 | Max Abs sRGB 误差 |
| :--- | :---: | :---: | :---: |
| `fuji_classic_chrome` | `17³` | `0.000000` | `0.000003` |
| `fuji_classic_neg` | `17³` | `0.000000` | `0.000008` |
| `kodak_portra_400` | `17³` | `0.000000` | `0.000004` |
| `kodak_gold_200` | `17³` | `0.000000` | `0.000011` |
| `japanese_airy` | `17³` | `0.000000` | `0.000007` |
| `cinematic_teal_orange` | `17³` | `0.000000` | `0.000014` |
| `nordic_muted` | `17³` | `0.000000` | `0.000002` |
| `editorial_clean` | `17³` | `0.000000` | `0.000023` |
| `moody_emerald` | `17³` | `0.000000` | `0.000009` |
| `leica_monochrome` | `17³` | `0.000000` | `0.000000` |

### 1.3 18 项像素级 CIEDE2000 回归结果（18/18 PASS）

| Case ID | 覆盖阶段 | Mean $\Delta E_{00}$ | P95 $\Delta E_{00}$ | P99 $\Delta E_{00}$ | RGB MAE (u8) | Rust 耗时 | 结论 |
| :--- | :--- | :---: | :---: | :---: | :---: | :---: | :---: |
| `C00_identity` | Stage 1 & 14 直通 | `0.0000` | `0.0000` | `0.0000` | `0.000` | `106 ms` | PASS |
| `C01_wb_tone` | Stage 3 WB/EV + Stage 4 Tone/Contrast | `0.0063` | `0.0000` | `0.3324` | `0.008` | `101 ms` | PASS |
| `C02_presence` | Stage 5 固定 256px 金字塔 Clarity/Dehaze | `0.0553` | `0.3904` | `0.6155` | `0.069` | `101 ms` | PASS |
| `C03_curve` | Stage 6 Fritsch-Carlson 曲线（RGB + Red） | `0.0237` | `0.2157` | `0.4234` | `0.026` | `101 ms` | PASS |
| `C04_3way` | Stage 7 三向色轮（Lift/Gamma/Gain） | `0.0097` | `0.0000` | `0.3518` | `0.015` | `88 ms` | PASS |
| `C05_hsl` | Stage 8 8 通道 OKLab HSL | `0.0105` | `0.0000` | `0.3769` | `0.013` | `104 ms` | PASS |
| `C06_vibrance_sat` | Stage 9 肤色保护自然饱和度 + 饱和度 | `0.0089` | `0.0000` | `0.3583` | `0.011` | `95 ms` | PASS |
| `C07a_semantic_mask_f0` | Stage 10 天空语义蒙版（`feather=0.0`）+ 径向 | `0.0133` | `0.0000` | `0.4411` | `0.014` | `127 ms` | PASS |
| `C07b_semantic_mask_f35` | Stage 10 天空语义蒙版（`feather=0.35`） | `0.0134` | `0.0000` | `0.4461` | `0.014` | `125 ms` | PASS |
| `C08a_lut_server` | Stage 11 3D LUT（服务端 `rgba32f_flat`） | `0.0152` | `0.0000` | `0.4607` | `0.014` | `79 ms` | PASS |
| `C08b_lut_browser_fallback` | Stage 11 3D LUT（浏览器内置离线回退） | `0.0152` | `0.0000` | `0.4607` | `0.014` | `77 ms` | PASS |
| `C09_usm_grain` | Stage 12 USM + PCG32 虚拟 2048px 颗粒 | `0.0084` | `0.0000` | `0.3578` | `0.009` | `84 ms` | PASS |
| `C10_denoise` | Stage 12a YCrCb 5-tap + 2-pass à-trous 降噪 | `0.0098` | `0.0000` | `0.3662` | `0.011` | `104 ms` | PASS |
| `C11_geom_inv_mask` | Stage 2 旋转/翻转/裁切 + Stage 10 逆几何蒙版 | `0.1040` | `0.5345` | `0.7800` | `0.120` | `76 ms` | PASS |
| **`C12_full14_server_lut_f25`** | **全部 14 阶综合（`feather=0.25`，服务端 LUT）** | **`0.0528`** | **`0.3917`** | **`0.6050`** | **`0.065`** | **`188 ms`** | **PASS** |
| `C13_full14_server_lut_f00` | 全部 14 阶综合（`feather=0.0`，服务端 LUT） | `0.0529` | `0.3919` | `0.6055` | `0.065` | `183 ms` | PASS |
| **`C14_full14_browser_default`** | **全部 14 阶综合（浏览器离线内置 LUT 默认路径）** | **`0.0528`** | **`0.3917`** | **`0.6050`** | **`0.065`** | **`174 ms`** | **PASS** |
| `C15_denoise_usm_grain` | Stage 12a 降噪 + 降噪后 USM + PCG32 颗粒 | `0.0107` | `0.0000` | `0.3777` | `0.012` | `97 ms` | PASS |

> **关键结论**：全部 14 阶完整管线（含局部语义蒙版羽化、3D LUT、降噪后 USM 与虚拟 2048px 颗粒）实测 Mean $\Delta E_{00} = 0.0528$、P99 $= 0.6050$，比设计门禁（`< 1.0` / `< 2.5`）严格近 20 倍；且服务端下发 LUT 与浏览器内置 LUT 两条路径误差完全一致（`0.0528`）。

---

## 二、真实多模态 VLM 调色消融基准（Group A vs Group B）

### 2.1 实验配置与模型说明（实测）
- **评测时间**：`2026-12-11T18:55:38Z`（本地 2026-12-12）
- **测试引擎**：真实发布版 `engine/target/release/kroma-engine.exe` + `server/bin/kroma-bench.exe`
- **多模态执行通道**：
  - 本机直连 OpenAI API Key 在测试期间触发组织余额耗尽（HTTP `429 insufficient_quota`），代码库已同时保留直连 OpenAI 兼容协议（含 `gpt-5*/6*/o3*/o4*` 的 `max_completion_tokens` 适配）与本机 Codex CLI 多模态通道（`--llm-provider codex`）；
  - 本轮 6 图真实多模态消融评测经 `--llm-provider codex` 实跑完成：
    - **调色 VLM 模型**：`gpt-5.6-sol`
    - **轻量文本模型**：`gpt-5.6-luna`
    - **异构视觉盲评裁判**：`gpt-6-astra`（每次评测随机决定左右位置并隐藏分组身份，评完后还原 A/B 映射）
- **对照设计**：
  - **Group A（Naive VLM）**：单模态直出完整 `EditRecipe` JSON，无确定性求解器、无语义区域工具、无视觉渲染自检闭环（仅在系统层面同等挂载锁定拦截与 Critic 打分用于客观对比）。
  - **Group B（Kroma Harness v1.1）**：完整四级路由、`PRE_PERCEIVE` 光学诊断 + 语义区域清单、确定性求解器（`auto_tone` / `fit_reference_transfer`）、结构化局部语义调整工具、有界视觉自检（≤2 次视觉调用）、多轮当前渲染图 + `diff_chips` 账本注入、纯文本修复轮图像剥离与物理门禁 Critic v2。

### 2.2 汇总指标对比

| 指标 | Group A (Naive VLM) | Group B (Kroma Harness v1.1) | 说明 |
| :--- | :---: | :---: | :--- |
| **异构视觉盲评胜率（`gpt-6-astra`）** | 1 / 6（16.7%） | **5 / 6（83.3%，平局 0）** | 随机左右置换盲评 |
| **多轮锁保护零误覆写率** | 100.0% | **100.0%** | 0 违例 |
| **Critic 一次/最终通过率** | 100.0% | 83.3%（5 PASS, 1 WARN, **0 FAIL**） | Case 5 刻意深邃森系触发 `WARN (90)`，且盲评胜出 |
| **Critic 均分** | 100.00 | 98.33 | — |
| **总 LLM 调用次数** | 8 次（全视觉） | 14 次（13 视觉 + 1 文本） | Group B 含多轮与 1 次视觉渲染复核 |
| **Completion Output Tokens（实测）** | `5,934` | **`5,418`**（更低 -8.7%） | 结构化工具补丁比直出全量配方更紧凑 |
| **Codex CLI 实测总 Tokens（含 CLI 壳开销）** | `158,422`（¥0.532/图） | `309,505`（¥0.984/图） | 见下方开销拆解说明 |
| **Codex CLI 实测平均 / P95 耗时** | `38.9 s` / `55.8 s` | `56.4 s` / `89.4 s` | 含子进程冷启动与 CLI 提示词开销 |
| **扣除 CLI 壳开销后直连 API 推算（推断）** | ~`2,900` tok/图 | ~`9,600` tok/图（约 **¥0.08–0.12/图**） | 按直连 OpenAI API 去除约 `17.6k/call` CLI 固定系统提示词估算；Tier 0a 为 ¥0，Tier 2 批量传播摊薄至 <¥0.01/图 |

> **关于实测 Token 与耗时的口径说明**：本轮实测使用 `--llm-provider codex` 调用 `codex exec`，每次调用会由 Codex CLI 自动注入约 `17,600` tokens 的通用编码代理系统提示词与工具壳（占实测 Prompt Token 的 ~80–89%）。因此上表同时如实列出「Codex CLI 实测原值」与「扣除 CLI 固定系统提示词后的直连 API 估算值」；待直连 OpenAI 兼容端点额度就绪后，可直接运行同一条 `kroma-bench` 命令复测直连延迟与账单。

### 2.3 逐用例详细结果与盲评理由（6 例真实 Nikon Z 30 照片）

| Case ID | 场景与提示词 | A Critic | B 路由 / Critic | 盲评胜者 | 异构裁判（`gpt-6-astra`）盲评摘要 |
| :--- | :--- | :---: | :---: | :---: | :--- |
| `case_01_daylight_sky` | 日光蓝天 + 语义压暗 + 白平衡锁<br>*「调出日系胶片通透感，天空压暗微偏青蓝、暗部不要死黑」* | PASS (100)<br>高光截断 `1.67%` 未改善 | `standard` / PASS (100)<br>高光截断 `1.67% → 0.00%`<br>`mask_halo = 0.000` | **B**（互换） | B 候选天空压暗并微偏青蓝，更贴合日系胶片清透冷调；水面暗部保留波纹层次，整体明暗更协调；A 候选天空偏亮偏鲜蓝、风格调整较弱。 |
| `case_02_night_lowkey` | 低光暗调 + 电影青橙 + 噪点门禁<br>*「电影青橙质感，保留暗部细节层次，不要拉出太多噪点」* | PASS (100)<br>高光 `6.30%` / 暗部 `16.33%` 几乎未动 | `standard` / PASS (100)<br>高光 `6.30% → 0.00%`<br>暗部 `16.33% → 13.06%`<br>等效 ISO `2453` | **B**（互换） | B 候选青绿色暗部与暖橙灯笼形成明确电影青橙对比，冷暖分离自然，暗部植被层次清晰且无明显提亮噪点；A 候选接近原片。 |
| `case_03_golden_warm` | 暖金胶片 + 多轮跨版本精修<br>T1:*「柯达胶片暖金夕阳氛围…」* → T2:*「还是太黄了，保留第一版通透感」* | PASS (100) | `standard` / PASS (100)<br>2 轮 4 次视觉闭环<br>高光 `0.00%` | **B** | B 候选呈现更明显的柯达胶片暖金色与夕阳氛围，暗部层次舒展，叶片高光保留纹理无溢出；A 候选偏暗偏黄绿。 |
| `case_04_high_contrast_backlit` | 大光比逆光救片 + 相对高光门禁<br>*「大逆光救片：拉回高光层次、柔和提亮暗部主体，保持自然通透不发灰」* | PASS (100)<br>高光 `38.56% → 0.00%` | `standard` / PASS (100)<br>高光 `38.56% → 0.00%` | **A** | 两者均彻底救回 `38.56%` 过曝天空；但 A 候选天空保留更清透蓝色与金黄叶色；B 候选在 `auto_tone` 后再次叠压高光/曝光，整体略偏暗偏灰。 |
| `case_05_foliage_nature` | 自然绿植 + 富士森系分色<br>*「富士经典负片森系质感，把绿叶往墨绿偏一点、整体层次更深邃」* | PASS (100) | `standard` / **WARN (90)**<br>`shadow_crush=10.06% (+9.82%)` | **B**（互换） | B 候选将绿叶压向克制墨绿、压低黄绿饱和度，暗部与亮叶层次更深邃，颗粒感贴合富士经典负片；A 候选仍偏鲜亮黄绿。 |
| `case_06_reference_transfer` | 参考图风格解耦迁移<br>*「参考这张样片的温暖胶片编辑色调与柔和反差，迁移到目标图上」* | PASS (100) | `reference` / PASS (100)<br>高光 `1.67% → 0.00%` | **B**（互换） | B 候选色温更暖、蓝色更克制、反差更柔和，准确迁移温暖胶片编辑方向；A 候选仍偏冷偏蓝。 |

### 2.4 消融发现与 v1.2 演进洞察
1. **为什么 Harness 能以 83.3% 胜率显著拉开差距**：
   - Naive VLM 在单次盲猜 JSON 数值时普遍趋于保守（`case_01`、`case_02`、`case_05`、`case_06` 均被盲评裁判指出「接近原片、风格调整较弱」），且缺乏语义区域蒙版能力；
   - Kroma Harness 将「找基准与防炸片」交给确定性光学求解器（`auto_tone`、`fit_reference_transfer`），将「局部保护与精准压暗」交给 Guided-Filter 语义蒙版，再让 VLM 看到真实渲染图做 1 轮高杠杆微调，从而在保持 0 FAIL 物理底线的同时敢于做出克制而准确的风格表达。
2. **Critic v2 `WARN` vs `FAIL` 分级验证成功**：
   - 在 `case_05` 中，用户明确要求「森系墨绿、层次更深邃」，暗部占比增量 `+9.82%` 落在 `WARN (+5%..+12%)` 区间而非 `FAIL (>+12%)`——系统保留了风格意图、仅输出透明 `WARN` 提示与调参建议，最终盲评大幅胜出，证明相对门禁不会扼杀刻意低照度/深邃风格。
3. **唯一失分用例 `case_04` 揭示的明确优化点（v1.2 待办）**：
   - 当原片存在大面积高光过曝（`before.highlight_clip > 15%`）时，`auto_tone` 已施加负向曝光与高光回收，VLM 若再次叠加负曝光会导致天空偏暗偏灰。后续版本可在 `auto_tone` 返回值中附带「后置亮度均值与天空区域亮度 (`post_sky_luma`)」，引导 VLM 在高光已救回时优先通过 `tone.shadows` 与 `whites` 拉开主体通透感，而非继续降全局曝光。

---

## 三、全栈工程与安全回归摘要（实测）

- **全栈 E2E 与攻防回归（25/25 PASS）**：覆盖双端口隔离（公网 `/metrics` 严格 `404`）、多租户 16 端点跨租户 `404` 隔离、HMAC 1 字节篡改 `403`、解压炸弹 `30000×30000` / 损坏 JPEG / 超限 `.cube` 拦截、批量导出路径穿越 `400` 拦截、并发批量 ZIP 导出、Tier 0a 扩展直通（`曝光加0.3` / `旋转90度` / `回到第一版`）、`local:` + `local_ops:` 双前缀服务端防覆写锁、生产模式 fail-closed 校验与零日志 Bearer Token 泄漏。
- **三端静态与单元测试**：
  - Rust：`cargo clippy --all-targets -- -D warnings` 0 警告，`cargo test` **36/36 PASS**；
  - Go：`go vet ./...` 0 警告，`CGO_ENABLED=0 go test -count=1 ./...` **12/12 包 PASS**；
  - Web：`pnpm test`（**8/8 `check:design` 门禁 0 违例** + **19/19 Vitest PASS**），`pnpm typecheck` 0 错，`pnpm build` 产出 `92.20 kB` gzip JS + `8.34 kB` gzip CSS；
  - 真实浏览器视觉验收（`1440×900` / `1280×800` 暗房态 + 批量对比墙）：0 Console 错误、0 WebGL Shader 错误、0 HTTP `≥400` 请求。
