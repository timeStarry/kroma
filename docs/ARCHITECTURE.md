# Kroma 系统架构与双端渲染契约（`ARCHITECTURE.md` · v1.1）

> 经首席架构师、产品经理、设计总监三方评审修订定稿。

## 一、总体 B/S 多租户架构

```mermaid
flowchart LR
  Browser["Web Studio (SolidJS + Single WebGL2 Context)"] -->|HTTPS REST + Fetch SSE| GoAPI["kromad Public API (:8090)"]
  Browser -->|Bucketed HMAC URL| GoAPI
  Ops["ops.tsio.top / Prometheus"] -->|Tailnet / Loopback Only| GoOps["kromad Internal Ops (:18092)"]

  GoAPI --> Auth["Tenant Auth & Atomic Quota Reservation"]
  GoAPI --> Store[("SQLite WAL Dual-Pool\nwriteDB:1 (IMMEDIATE) / readDB:N (query_only)")]
  GoAPI --> ObjStore[("ObjectStore\nt/<tenant_id>/...")]
  GoAPI --> Harness["Bounded Agent Harness\n(3-Tier Router · Progressive Tools · Lock Gate · DAG)"]

  Harness -->|Server-Env OpenAI-Compat API| LLM["VLM & Fast-Text Models"]
  Harness --> FastPool["Rust Interactive Pool\n(Perceive · Critic · 1024px Sandbox)"]
  GoAPI --> HeavyPool["Rust Heavy Pool\n(Decode · Regions · Full-Res & Batch Export)"]

  FastPool --> Scratch["Per-Request 0700 Scratch Dir\n(Zero Base64 over stdio)"]
  HeavyPool --> Scratch
```

### 关键架构不变量
1. **双泳道 Go ↔ Rust Worker Pool（零 Base64、必杀脏进程）**：
   - 拆分为 **`interactivePool`**（高优低内存，服务 Perceive / Critic / 1024px 沙箱）与 **`heavyPool`**（低并发高内存配额，服务上传解码、语义蒙版与全分辨率/批量导出），防止全尺寸导出饿死交互请求；
   - Go 与 Rust 之间仅经由按请求隔离的临时目录交换文件路径，stdio NDJSON 载荷硬上限 `2 MB`，严禁大图 Base64 过管道；
   - Go 独立 goroutine 持续排空 Rust `stderr` 防管道死锁；每 worker 串行校验单调 `req_id`；任何 `ctx.Done()`、超时、协议错位或异常退出，**立即强杀进程并清理临时目录，严禁归还脏 worker 至池中**。
2. **双端口物理隔离与运维端口对齐**：
   - 公网/业务端口 `:8090`：前端静态资源、`/api/v1/*`、SSE 流 `/api/v1/agent/runs/{run_id}/stream`（客户端采用 `fetch` + `Authorization` Header，严禁 `?token=`）、分桶 HMAC 签名媒体 `/media/...`（严禁挂载 `/metrics`）；
   - 内网运维端口：本地默认 `127.0.0.1:18092`；容器内监听 `:18092`，`deploy/docker-compose.yml` 仅发布 `127.0.0.1:18092:18092` 与 `100.99.0.5:18092:18092`（严禁 `0.0.0.0:18092`），与 `ops.service.json` 探活和 Prometheus 抓取完全对齐。
3. **三道安全与防炸弹防线**：
   - 上传入口 `http.MaxBytesReader`（50 MB）；Rust 仅读头预检 `max_dim <= 16384`、`max_pixels <= 80_000_000`；自定义 `.cube` 限制 `<= 4 MB` 且网格尺寸仅允许 `{17, 33, 65}`；EXIF 仅白名单提取光学标签（`<= 16 KB`，剥离 GPS/MakerNote）；
   - 租户硬隔离：LLM 工具严禁传 `tenant_id`，单图会话强制覆盖为会话所属 `asset_id`，全表 SQL 强制 `WHERE tenant_id = ?`，对象键统一前缀 `t/<tenant_id>/`；
   - 时间分桶 HMAC 媒体 URL：签发 `HMAC-SHA256(kid|tenant_id|object_key|purpose|exp_bucket)`（15 分钟时间桶、有效期 30–45 分钟，浏览器命中缓存）；无 DB 前置 `hmac.Equal` 拦截；响应强制 `Cache-Control: private, max-age=900, immutable` + `X-Content-Type-Options: nosniff`。

---

## 二、双端同构 14 阶 `EditRecipe v2` 渲染契约

`engine/src/pipeline.rs`（Rust `f32` CPU）与 `web/src/engine/webgl.ts`（WebGL2 GLSL ES 3.00）执行**严格一致的 14 阶顺序与公式**，工作色域明确为 **Linear Rec.709 / sRGB**（广色域输入解码时平滑映射，前端上传强制 `UNPACK_COLORSPACE_CONVERSION_WEBGL = NONE`，多 Pass FBO 强制 `RGBA16F` + `highp float/int`），自动化 CI 校验 $\Delta E_{00}$ 均值 `< 1.0`、P99 `< 2.5`：

| 阶次 | 模块 | 精确双端同构契约 |
| :--- | :--- | :--- |
| 0 | **EXIF Orientation 规范化** | 上传解码与全分辨率导出入口强制执行同一 `apply_exif_orientation`（转正为 Top-Left，导出写 `Orientation=1`），作为几何与语义蒙版的唯一基准坐标系 |
| 1 | **Linearize** | 按源色彩空间 EOTF 转线性 `f32` RGB 并转换至线性 Rec.709 工作空间；工作底图采用 `4:4:4 JPEG (Q=95)` 消除暗部 4:2:0 块效应 |
| 2 | **Geometry** | 逆向重采样：`rotate_90` → `angle (-45..45°)` → `flip_h/v` → 归一化 `crop`（双端统一双线性/精确中心采样约定） |
| 3 | **WB & Exposure** | 相对 5500K Mired Bradford 对抗增益（Rec.709 亮度归一）× $2^{\text{EV}}$ |
| 4 | **Global Tone** | 平滑亮度权重 `highlights`、`shadows`、`whites`、`blacks` + `0.18` 中灰锚定对比度 S 曲线（保留 `> 1.0` HDR 余量） |
| 5 | **Presence (固定 256px 金字塔)** | `clarity` 与 `dehaze` 均基于**固定长边 `256px` 下采样金字塔**计算的同款分离高斯低频场（双端 $O(1)$ 开销、跨 1024/2048/6000px 分辨率零漂移，去雾采用同金字塔局域最小通道与 D65 雾气基准，无全局排序规约） |
| 6 | **Tone Curve** | 映射至 sRGB 感知域查 256 项 Fritsch-Carlson 单调三次 Hermite LUT（`x > 1.0` 按末端斜率线性外推不截断 HDR），依次过主 RGB 与 R/G/B 通道后线性化还原 |
| 7 | **3-Way Color Grading** | `shadows` / `midtones` / `highlights` `{ hue, sat, luma }` + `balance` + `blending`：按感知亮度平滑三区权重在线性光施加色度偏置与明度增益 |
| 8 | **8-Band OKLab HSL** | 红/橙/黄/绿/青/蓝/紫/洋红 8 通道分色 + 中性灰门控 + 保色域投影；GLSL 立方根强制 `sign(x) * pow(max(abs(x), 0.0), 1.0/3.0)` 杜绝 `NaN` |
| 9 | **Global Color** | OKLab `vibrance`（肤色色相保护）+ 线性 `saturation` |
| 10 | **Local Adjustments（前移至 3D LUT 之前！）** | 最多 8 层有序局部调整（仍在场景参考线性光下修复天空/肤色，避免被 LUT 提前截断）：支持**语义蒙版**（以逆几何 `uv_src = inv_geometry(uv_out)` 采样 Guided-Filter 精修单通道遮罩，越界返 `0.0`）或**参数光效**（在宽高比校正后的 `uv_out` 评估 `linear`/`radial`/`luma_range`/`color_range`）。局部 `clarity` 复用进入本阶前的单次低频缓冲，不重算模糊（零 Pass 爆炸） |
| 11 | **3D LUT Creative Look** | 内置精选 17³ / 33³ `.cube` 胶片/编辑感 Look 或租户自定义 `.cube`：默认在 `srgb` 域（对 `> 1.0` 保留亮度比防硬截断）执行**双端完全一致的四面体插值**（WebGL2 使用 `RGBA16F + GL_NEAREST + texelFetch`），再线性化与原帧按 `strength (0..100)` 混合 |
| 12 | **Detail & Organic Film Grain** | 边缘掩码 USM 锐化 + 可选轻量降噪（并行分块保留 `halo pad`）；胶片颗粒（`amount/size/roughness`）采用**双端一致的 PCG32 `u32/uint` 整数位哈希**，按裁切后左上角归一化 UV × 固定虚拟 `2048px` 网格做双线性值噪声，乘中灰钟形权重 |
| 13 | **Highlight Roll-off** | $C^1$ 连续软肩 `[0.985, 1.015] → [0.985, 1.0]` |
| 14 | **Gamut Encode & Export** | 输出 `sRGB`（或带 ICC 转换的 `Display P3` / `Adobe RGB`），支持保留/脱敏 EXIF、导出 **Lightroom 兼容 `.xmp`**（清晰标注映射与非映射项）以及导出标准 **`33³ .cube` 3D LUT** |

### 语义区域提取策略（诚实边界 + 可插拔演进）
- **MVP 引擎内建（纯 CPU `< 40ms`）**：多特征感知区域检测（`sky`、`skin`、`foliage`、`subject` 显著性中心加权主体、`background` 互补、`highlights_zone`、`shadows_zone`）+ **快速 $O(N)$ Box Guided Filter（以原图亮度引导边缘贴合）**，输出 `512px` 单通道 8-bit 遮罩 PNG + **每区域置信度（`confidence: 0..1`）**与独立光学统计；低置信区域自动提示 Agent 降权或改用柔和过渡。
- **v1.5 可插拔接口**：预留统一 `MaskProvider` 适配接口，可无缝挂载外部 ONNX / GPU BiRefNet / SAM-2 分割服务产出相同格式单通道遮罩，零改动接入渲染与前端链路。

---

## 三、多租户 SQLite WAL 数据模型与并发安全

- `modernc.org/sqlite` 连接 DSN 强制注入连接级 PRAGMA：`_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)`，`readDB` 追加 `&_pragma=query_only(1)`。
- 核心表（全部带 `tenant_id` 复合索引）：
  - `tenants`, `users`, `sessions`, `api_keys`
  - `quota_reservations`（Agent 启动前在 `writeDB` 单事务原子预扣最大预算，结束多退少补，消除并发超刷 TOCTOU）
  - `projects`, `assets`（两阶段惰性预处理状态：`thumb_ready` → `work_ready` → `regions_ready`）
  - `revisions`（Revision DAG，含 `expected_head` 乐观锁、`author_type`、`recipe_json`、`layer_meta_json`、`locked_fields_json`、`critic_json`、`summary`、`intent_tags_json`、`diff_chips_json`）
  - `custom_looks`（租户自定义 `EditRecipe` 预设或 `.cube` 3D LUT）
  - `batches`, `batch_items`, `export_jobs`（异步批量导出 ZIP / XMP / LUT 任务与进度）
  - `agent_runs`, `agent_events`（含沙箱临时候选表 `sandbox_candidates` 及定时 GC）
  - `taste_profiles`（项目级与租户级审美偏好卡，上限 `600 runes / 2 KB`）

---

## 四、核心 HTTP / SSE 接口契约

- 认证与账户：`POST /api/v1/auth/dev-login`（仅非生产）、`POST /api/v1/auth/api-keys`、`GET /api/v1/me`
- 项目与资产：`POST/GET /api/v1/projects`、`POST /api/v1/projects/{id}/assets`、`GET /api/v1/assets/{id}`、`GET /api/v1/assets/{id}/regions/{region}/mask`
- 暗房修订与锁定：
  - `POST /api/v1/assets/{id}/revisions`（支持 `expected_head_revision_id` 乐观并发）
  - `POST /api/v1/assets/{id}/head`（切换活跃版本/采纳 Variant 候选分支）
  - `PATCH /api/v1/assets/{id}/locks`（更新字段级/分组级防 AI 覆写锁）
- Agent 运行与 SSE：
  - `POST /api/v1/assets/{id}/agent/runs`（`mode: "auto"|"standard"|"variants"|"reference"`，绑定 `base_revision_id`）
  - `GET /api/v1/agent/runs/{run_id}/stream`（Fetch + `Authorization` Header + `Last-Event-ID`；事件：`route` / `preview_candidate` / `tool_start` / `tool_result` / `critic` / `variants_ready` / `committed` / `conflict` / `safe_abort` / `done`）
  - `POST /api/v1/agent/runs/{run_id}/cancel`
- 风格库与审美记忆：`GET/POST/DELETE /api/v1/looks`、`GET/PUT /api/v1/taste`
- 导出与批处理：
  - `POST /api/v1/assets/{id}/export`（`format: "jpeg"|"png"|"xmp"|"cube"|"json"`）
  - `POST /api/v1/projects/{id}/batches/cluster`、`PATCH /api/v1/batches/{id}/clusters`、`POST /api/v1/batches/{id}/propagate`、`POST /api/v1/batches/{id}/export`、`GET /api/v1/exports/{job_id}`
- 媒体分发：`GET /media/{token}`（时间分桶 HMAC 签名直出）
- 内网运维（`:18092`）：`GET /healthz`、`GET /metrics`。
