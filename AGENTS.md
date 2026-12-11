# Kroma 仓库工程契约（`AGENTS.md` · v1.1）

本文件定义 `d:\Project\kroma`（**Kroma** — 多租户 B/S 参数化 AI 调色工作台与 Agent 服务）的架构边界、锁定技术栈、验证命令与不可越过的工程红线，补充并服从上层 `d:\Project\AGENTS.md`。

## 一、产品定位、ICP 与商业化边界

- **产品**：Kroma，面向视觉内容创作者（小红书/社媒/品牌电商内容团队）与商业摄影师前期定调的**多租户 B/S 参数化 AI 调色 Agent 服务**。
- **与重型人像精修工具（如像素蛋糕）的错位**：
  - 不做黑盒像素生成/液化/中性灰磨皮；专注**100% 原片无损、参数化非破坏调色（`EditRecipe v2`）+ 语义区域光影塑形 + 肤色保护参考图迁移 + 成组锚点一致性传播**；
  - **商业转化漏斗**：工作台 WebGL2 调色与合理月度 AI 试调极低门槛免费开放，以**全分辨率无水印导出、批量 ZIP 导出、自定义 Look/LUT 资产沉淀、Lightroom 兼容 `.xmp` 与 `33³ .cube` 3D LUT 导出**作为核心付费卡点（内部用 VLM Token 预算做防刷与 COGS 管控，不向终端用户售卖“Token 包”）。
- **MVP 输入与色域诚实边界**：
  - MVP 聚焦 **8-bit 摄影成片与高品质栅格图（JPEG/PNG/WebP/TIFF，含 EXIF 方向规范化）**，内部工作空间为 **Linear Rec.709 / sRGB**，确保浏览器 WebGL2 与服务端 Rust 导出 $\Delta E_{00}$ 均值 `< 1.0`；
  - 14-bit 相机 RAW 线性高宽容度直通与 Linear Rec.2020 广色域工作空间明确归入 v1.5（已在引擎预留 `LinearImageF32` 接口）。

## 二、锁定技术栈与目录职责

```text
kroma/
├── AGENTS.md                  # 本仓库工程契约
├── DESIGN.md                  # 暗房纯中性灰设计系统与专业控件规范（v1.1）
├── ops.service.json           # tsio-service-ops 可观测与 Prometheus 注册清单
├── docs/
│   ├── ARCHITECTURE.md        # B/S 多租户架构、14 阶双端同构契约、数据模型与全量 API（v1.1）
│   ├── HARNESS.md             # 有界 Agent Harness 状态机、渐进工具集、物理 Critic 与 Eval 规范（v1.1）
│   ├── BENCHMARK.md           # 真实多模态 VLM 基准测试与多轮消融实测报告
│   └── REVIEW_LOG.md          # 产品 / 设计 / 架构 / QA 多轮评审与收敛记录
├── engine/                    # 纯 Rust 无头影像与色彩计算引擎 (`kroma-engine`)
├── server/                    # Go 1.24+ 多租户 B/S 控制面、Harness 编排器与 Benchmark CLI (`kromad`, `kroma-bench`)
├── web/                       # SolidJS + Vite + TypeScript 单上下文 WebGL2 暗房工作台
└── deploy/                    # 多阶段 Docker 构建与双端口/日志轮转编排
```

| 层级 | 锁定选型 | 核心红线 |
| :--- | :--- | :--- |
| **影像内核 (`engine/`)** | Rust 1.90+（无 Tauri、无 SQLite、无全局可变状态） | 全流程 `f32` 线性光，严格防解压炸弹（`max_dim <= 16384`, `max_pixels <= 80MP`），与 `web/src/engine/webgl.ts` 保持 14 阶数学同构 |
| **后端与 Harness (`server/`)** | Go 1.24+、`net/http`、纯 Go SQLite WAL 双池（`modernc.org/sqlite`，`CGO_ENABLED=0`） | DSN 注入连接级 PRAGMA；`writeDB` 写事务内**严禁**网络 I/O 或引擎 IPC；双泳道 Rust Worker Pool（零 Base64 过 stdio，脏进程必杀）；双端口隔离（`/metrics` 仅内网）；所有资源按 `tenant_id` 强制隔离 |
| **前端工作台 (`web/`)** | SolidJS + Vite + TypeScript + 单上下文 WebGL2 | 纯等通道中性暗房灰（`R === G === B`）、语义 Token（`--kr-*`）、`100dvh` 视口锁定、零 Emoji、仅 `transform`/`opacity` 过渡、通过 8 条 `pnpm run check:design` 门禁 |

## 三、不可越过的工程红线

1. **双端像素同构（Visual Parity）**：`engine/src/pipeline.rs` 与 `web/src/engine/webgl.ts` 的 14 阶顺序（Local 先于 3D LUT）、固定 256px 金字塔 Clarity/Dehaze、PCG32 位哈希 Grain、sRGB 域四面体 3D LUT 与逆几何语义蒙版采样必须严格对齐，CI 校验 $\Delta E_{00}$ 均值 `< 1.0`、P99 `< 2.5`。
2. **机密、SSRF 与对外署名纯净**：真实 `OPENAI_API_KEY`、租户 Token、`.env`、用户原片绝不进入仓库、提交、日志或 API 响应；`OPENAI_BASE_URL` 仅由服务端环境变量配置；SSE 严禁通过 query string 传 Token；Git 提交与文档禁止出现任何代理/模型署名。
3. **字段级防 AI 覆写锁（服务端硬强制）**：所有 `locked_fields` 与用户近期手调归属在 `propose_recipe` 渲染与 Critic 校验**之前**由 Go Harness 强制拦截，不交给 LLM 传参控制；并发编辑采用 `expected_head_revision_id` 乐观锁与字段级三向合并。
4. **生产 Fail-Closed**：`APP_ENV=production` 时缺少必要密钥、密钥熵 `< 32` 字节或开启 `DEV_AUTH_ENABLED=true` 必须拒绝启动。

## 四、标准验证命令

```powershell
# 1. Rust 引擎
$env:PATH = "C:\Users\timeStarry\.cargo\bin;$env:PATH"
cargo test --manifest-path engine/Cargo.toml
cargo clippy --manifest-path engine/Cargo.toml --all-targets -- -D warnings

# 2. Go 服务端与 Harness
$env:PATH = "C:\Users\timeStarry\sdk\go1.24.4\bin;$env:PATH"
$env:CGO_ENABLED = "0"
Push-Location server; go vet ./...; go test ./...; Pop-Location

# 3. Web 前端与 8 条设计系统门禁
Push-Location web; pnpm test; pnpm typecheck; pnpm build; Pop-Location
```
