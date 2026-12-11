# Kroma

> 多租户 B/S 参数化 AI 调色工作台与有界 Agent 服务（Multi-Tenant Parametric AI Color-Grading Studio & Agent Service）

Kroma 围绕 **Deterministic-First Harness** 构建，与重型像素生成/磨皮类修图工具形成结构错位：100% 保留原始像素，通过双端同构的 14 阶 `EditRecipe v2` 线性光渲染管线（Rust `f32` CPU ↔ 浏览器单上下文 WebGL2）、确定性光学求解器、Guided-Filter 语义区域蒙版、服务端硬强制防 AI 覆写锁、物理门禁 Critic v2 与成组锚点一致性传播，实现更低单图成本、更快实时交互与更高出片稳定性。

---

## 核心特性

- **双端像素级同构 14 阶管线（零补丁实测 Mean $\Delta E_{00} = 0.0528$, P99 $= 0.6050$）**
  - Stage 0 EXIF 方向规范化 → Linear Rec.709 → Geometry → Bradford Mired WB + Exposure → Global Tone + 0.18 对比度 → 固定 256px 金字塔 Clarity/Dehaze → sRGB 域单调三次样条曲线（含 HDR `>1.0` 外推）→ 三向色轮（Lift/Gamma/Gain）→ 8 通道 OKLab HSL → 肤色保护 Vibrance/Saturation → **局部语义/参数蒙版（5-tap 十字羽化，先于 LUT 防止 HDR 截断）** → 3D LUT（10 套内置 OKLab 胶片/编辑 Look + 自定义 `.cube` `DOMAIN_MIN/MAX`，双端一致 6 单纯形四面体插值）→ 可分离 YCrCb + 2-pass à-trous 降噪 + 降噪后 USM + PCG32 虚拟 2048px 胶片颗粒 → $C^1$ 软肩 → 目标色域/ICC/EXIF/XMP/33³ `.cube` 导出。
- **有界多模态 Agent Harness（`server/internal/harness`）**
  - 四级成本路由：`Tier 0a` 确定性直通（0 LLM Token `<50ms`，含历史回退/口语数值/Look 切换）→ `Tier 0b` 纯文本微调（0 视觉 Token）→ `Tier 1` 有界 VLM（≤2 次视觉调用，多轮注入当前渲染图 + 历史账本，纯文本修复轮剥离图像不耗视觉预算）→ `Tier 2` 批量聚类/锚点传播 + Top-9 高清 `3×3` 联系表 1 次 VLM 自动修补离群帧；
  - 服务端硬强制字段级「防 AI 覆写锁」（`local:` / `local_ops:` / `region:` / 全局字段）+ 乐观并发字段级三向合并 + Revision DAG + `0%–150%` 实时 WebGL2 混合强度滑块。
- **多租户生产安全与可观测性**
  - Go 1.24+（`CGO_ENABLED=0`）+ SQLite WAL 读写双连接池（连接级 PRAGMA + 写事务零网络/IPC）+ 双泳道 Rust Worker Pool（零 Base64 过 stdio，脏进程必杀，空闲断链自愈）；
  - 全查询 `tenant_id` 隔离、时间分桶 HMAC-SHA256 媒体分发、解压炸弹与 `.cube` 尺寸硬门禁、双端口隔离（公网 `:8090` 禁 `/metrics`，内网 `:18092` 提供 `/healthz` 与 Prometheus `/metrics`，配套 `ops.service.json`）。

---

## 目录结构

```text
kroma/
├── engine/      # 纯 Rust 无头影像与色彩引擎 (`kroma-engine`)
├── server/      # Go 1.24+ 多租户控制面、Harness 与评测 CLI (`kromad`, `kroma-bench`)
├── web/         # SolidJS + Vite + TypeScript 单上下文 WebGL2 暗房工作台
├── deploy/      # 多阶段 Dockerfile 与双端口日志轮转 Docker Compose
├── docs/        # ARCHITECTURE.md · HARNESS.md · CONTRACTS.md · BENCHMARK.md · REVIEW_LOG.md
├── DESIGN.md    # 纯零彩度中性暗房设计规范与 8 条机器门禁
└── ops.service.json
```

---

## 本地构建与启动

### 环境要求
- Rust `1.90+`、Go `1.24+`、Node.js `22+`、pnpm `9+`

### 一键构建与测试

```powershell
# 1. 构建并验证 Rust 引擎
cargo clippy --manifest-path engine/Cargo.toml --all-targets -- -D warnings
cargo test --manifest-path engine/Cargo.toml
cargo build --release --manifest-path engine/Cargo.toml

# 2. 构建并验证 Go 控制面与 Benchmark CLI
$env:CGO_ENABLED = "0"
Push-Location server
go vet ./...
go test -count=1 ./...
go build -o bin/kromad.exe ./cmd/kromad
go build -o bin/kroma-bench.exe ./cmd/kroma-bench
Pop-Location

# 3. 验证 8 条设计系统门禁并构建 Web 工作台
Push-Location web
pnpm install --frozen-lockfile
pnpm test
pnpm typecheck
pnpm build
Pop-Location
```

### 启动开发服务

```powershell
Copy-Item .env.example .env
# 在 .env 中填入 OPENAI_API_KEY（如需启用在线多模态 VLM）
./server/bin/kromad.exe
# 浏览器打开 http://127.0.0.1:8090
# 内网健康检查与指标：http://127.0.0.1:18092/healthz 与 /metrics
```

---

## 文档索引

- [系统架构与双端渲染契约](docs/ARCHITECTURE.md)
- [Agent Harness 与工具体系规范](docs/HARNESS.md)
- [跨端共享 Wire 与数学契约](docs/CONTRACTS.md)
- [暗房设计系统规范](DESIGN.md)
- [真实多模态 VLM 消融基准报告](docs/BENCHMARK.md)
- [多角色迭代评审与 QA 回归日志](docs/REVIEW_LOG.md)
