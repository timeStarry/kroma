# Kroma 多角色迭代评审与演进日志（`REVIEW_LOG.md`）

## Round 1：v1.0 方案三方独立预审（2026-12-12）

在编写任何业务代码之前，启动三名独立只读子代理对 `AGENTS.md`、`DESIGN.md`、`docs/ARCHITECTURE.md`、`docs/HARNESS.md` 与 `ops.service.json` 执行蓝方证伪预审，识别并一次性闭环 20 项 P0 级规格与架构隐患：

1. **产品视角（`pm-reviewer`）**：锐化错位定位与导出变现漏斗；新增 `inspect_history` 与 `base_revision_id` 闭合跨版本精修；重算 Harness 预算表并前置 `PRE_PERCEIVE`；补齐批量 ZIP 导出、Top-9 高清 `3×3` 离群联系表、自定义 Look 与 `33³ .cube` 导出；引入 `<1s` 数学首帧与多轮视觉上下文折叠。
2. **设计视角（`design-reviewer`）**：严格零彩度等通道中性灰（`R === G === B`）；4 档响应式保证桌面舞台 `≥ 57.5%` 并消除顶栏/画布控件重复；确立单 WebGL2 上下文铁律；新增「生效锁定条」、防撒谎双态 Critic 徽章、5 大专业暗房控件与 8 条 `check:design` 门禁。
3. **架构视角（`architect-reviewer`）**：将 Local Adjustments 前移至 3D LUT 之前，明确 sRGB 域四面体插值与 `RGBA16F` 精度契约；固定 256px 金字塔 Clarity/Dehaze + PCG32 虚拟 2048px 颗粒 + Stage 0 EXIF 方向规范化；拆分为 `interactivePool` / `heavyPool` 双泳道（零 Base64 过 stdio，脏进程必杀）；加固防炸弹、时间分桶 HMAC、DSN 连接级 SQLite PRAGMA、配额原子预扣与 Fetch SSE Header 鉴权。

---

## Round 2：v1 MVP（`e5f5cf2`）四方源码级审计、真实浏览器对拍与全量修复

完成三端 MVP 首轮构建后，并行派遣 **产品经理 / 设计总监 / 首席架构师 / QA 审计官** 四名独立子代理执行源码级评审、20MP 真片端到端攻防压测及真实 Headless Chrome WebGL2 vs Rust 像素级 CIEDE2000 对拍。

### 发现并彻底闭环的核心缺陷
- **QA & 架构 P0（WebGL2 实机与双端数学同构）**：
  - 修复 `GLSL_HEADER` 缺失 `precision highp sampler3D;` 导致真实浏览器 WebGL2 100% 编译失败问题；
  - 修复 Stage 10 `int(-1.0 + 0.5) = 0` 向零截断导致天空语义蒙版被自减清零问题；
  - 将 WebGL2 Stage 10 蒙版羽化对齐为与 Rust 一致的 5-tap 十字空间羽化；
  - 将 Rust `engine/src/lut.rs` 的 10 套 OKLab 内置 17³ Look 精确移植至 `web/src/engine/looks.ts` 并补齐 `DOMAIN_MIN/MAX` 透传；
  - 拆分 WebGL2 Stage 12a 为可分离 YCrCb 5-tap 双边色度降噪 + 2-pass à-trous 双边亮度降噪，使 USM 严格基于降噪后纹理；
  - 对齐 Stage 2 越界填黑、`SRGB8_ALPHA8` 硬件线性采样、`RGBA16F` 无条件 `gl.LINEAR` 与 2 级 2×2 盒式金字塔降采样。
- **架构 & QA P0/P1（安全、并发与 Harness 预算）**：
  - 修复批量导出 `format` 未白名单校验的路径穿越与空 ZIP 静默 `done` 缺陷，增加并发信号量、优雅停机追踪与流式 `io.Copy` 写入；
  - 修复多轮精修给 VLM 发送未调原片而非当前渲染图的问题，并注入最近 3–5 轮对话与 `diff_chips` 账本；
  - 修复 `FoldVisionHistory` 在纯文本 Critic 修复轮误重发 1024px 图耗尽视觉预算的问题；
  - 修复 `lanePool` 超时 `cmd.Wait()` 与读管道竞态、关闭时孤儿进程泄漏，并新增空闲 worker 外部死亡透明自愈重连；
  - 统一 `local:` / `local_ops:` / `region:` 局部锁前缀并在提交前实时重读 DB 锁表；对齐 `.env.example` 与 `config.go`；修复 SSE 重连终态挂起竞态；兼容 `gpt-5/6/o3` 的 `max_completion_tokens`。
- **产品 & 设计 P0/P1（联调闭环与高杠杆升级）**：
  - 补齐登录/切项目恢复资产与偏好、在线内置样片走真实服务端、手调滑块自动同步修订、参考图 `?role=reference` 上传与按住 `R` 对比、自定义 Look ID/删除对齐、Variant/Conflict 真实 Revision ID 同步、Batch Wall 全契约归一化 + 真实异步 ZIP 下载；
  - 落地高杠杆升级：**「AI 调色混合强度滑块（0%–150%，0ms / 0 Token）」**、**Tier 2 批量 Top-9 离群帧 1 次 VLM 结构化自动修补（`POST /batches/{id}/audit`）**、扩展 Tier 0a 历史回退与口语指令；
  - 修复全局 `Tab` 劫持、`<960px` DOM 序与 `960–1179px` 初始互斥抽屉、胶片带导入按钮卸载、分屏手柄对齐、`detail/grain` 独立分组、`ColorWheel`/`ToneCurve` 键盘无障碍与离屏缓存、全站中文 `≥12px`、1280px 模式按钮防折行、批聚类冷暖/低照度标签方向与联系表完整 A–Z 字模。

### Round 2 QA 终审回归结果（裁决：**GO · P0 = 0 · P1 = 0**）
- **零补丁原版 Headless Chrome WebGL2 vs Rust CIEDE2000（18/18 PASS）**：
  - 全 14 阶综合（服务端 LUT & 浏览器离线内置 LUT）：Mean $\Delta E_{00} = \mathbf{0.0528}$，P99 $= \mathbf{0.6050}$（优于 `< 1.0` / `< 2.5` 门禁近 20 倍）；
  - Stage 12a 降噪 `C10_denoise`：Mean 从 `1.2872` 降至 **`0.0098`**（P99 `0.3662`）；
  - 天空语义蒙版 `C07a/b`：Mean 从 `2.18` 降至 **`0.0133 / 0.0134`**；
  - 旋转+裁切+逆几何蒙版 `C11`：Mean **`0.1040`** / P99 **`0.7800`**。
- **全栈 E2E 与攻防回归（25/25 PASS）** + **真实 Headless Chrome 实机截图验收（0 Console / 0 Shader / 0 HTTP ≥ 400 错误）**。
- **三端自动化检查**：Rust `36/36` + 0 clippy 警告；Go `12/12` 包 + 0 vet 警告；Web `8/8` 加固设计门禁（0 违例）+ `19/19` Vitest + `tsc` 0 错。

---

## Round 3：真实 6 图多模态 VLM 消融基准与收口（2026-12-12）

在 Round 2 全部修复与 P2 抛光（含 0%–150% WebGL2 AI 混合强度滑块、Tier 2 批量离群帧 VLM 自动修补、完整联系表 A–Z 字模、批聚类冷暖/低照度方向修正与 `lanePool` 空闲 worker 断链自愈）通过三端测试后，使用真实 Nikon Z 30 20.7MP 原片运行完整 6 场景多模态消融基准（`gpt-5.6-sol` + `gpt-5.6-luna`，异构盲评裁判 `gpt-6-astra` 随机左右置换）：

- **异构盲评胜率**：**Group B (Kroma Harness v1.1) 5 胜 1 负（83.3%，0 平局）**，在日光语义压暗（`case_01`）、低光电影青橙（`case_02`）、多轮跨版本去黄保通透（`case_03`）、富士森系分色（`case_05`）与参考图解耦迁移（`case_06`）全面胜出；
- **锁零误覆写**：100.0%（0 违例）；Critic 0 FAIL（5 PASS + 1 预期内深邃森系 WARN 90）；
- **唯一失分用例诊断（`case_04_high_contrast_backlit`）**：两者均彻底救回原片 `38.56%` 过曝高光（降至 `0.00%`），但 Group B 在 `auto_tone` 之后再次叠压全局曝光导致天空略偏暗灰，已沉淀为 v1.2 明确改进项（`auto_tone` 返回后置天空亮度反馈以防重复降曝）；详情见 [BENCHMARK.md](BENCHMARK.md)。

---

## Round 4：五领域异构高强度独立评审与全面加固（2026-12-12）

在 `main@6f72a21` 基准上并行发起覆盖 **UI/UX 布局、产品设计、系统架构、工程实现、信息安全** 五大领域的独立只读审查，逐条对照源码核验并一次性闭环所有高优先级与关键中优先级缺陷：

### 核心闭环项
1. **生产认证与安全边界**：
   - 新增基于 Go 1.24 标准库 `crypto/pbkdf2`（SHA-256, 210k 迭代）的正式口令认证链路（`GET /api/v1/auth/mode`、`POST /api/v1/auth/login`、`POST /api/v1/auth/logout` 与启动期 `ADMIN_EMAIL`/`ADMIN_PASSWORD` 管理员引导）及零彩度暗房登录界面 `LoginDialog`；
   - 收紧默认 `PUBLIC_LISTEN_ADDR=127.0.0.1:8090` 与 `DEV_AUTH_ENABLED`（仅限 `development`/`test`），清除 `.env.example` 示例密钥并封堵长度绕过熵校验的占位符；限制 API Key 管理仅限 `session` 凭据；分离认证不存在（`401`）与存储故障（`503`），前端仅在 `401` 清理会话 Token；收紧默认 CORS 为同源并补充 `X-Frame-Options: DENY` / `Referrer-Policy: no-referrer`；`Dockerfile` 强制 `--locked` / `--frozen-lockfile` 且仅授予 `/app/data` 运行用户写权限；`ops.service.json` 对齐真实 `ops-hub` 分组 `internal`。
2. **双端 14 阶数学同构终极对齐（Rust ↔ WebGL2）**：
   - 双端统一归一化 13-tap 高斯核（权重和精确为 `1.00000000`），WebGL2 以 `texelFetch` 单 pass 精确整数分箱面积平均替代近似双 pass 下采样，彻底消除 256px 金字塔低频偏差；
   - 修复 WebGL2 Stage 12a 色度降噪 `>50%` 切半径 3 分叉（固定半径 2）、Stage 10 径向零羽化与旋转越界反选误激活、Stage 6 下降曲线端斜率归零、Stage 13 软肩先于 P3/Adobe RGB 色域矩阵、最小输出尺寸 `1px` 与降级 RGBA8 禁止伪装高精度导出；
   - 强化语义蒙版与 `custom:` Look 前置完整性校验及 Stage 10 有限值护卫。
3. **并发、生命周期、Harness 与工作台状态机**：
   - 重构 `lanePool` 关闭广播（`closeCh` + `inFlight` 追踪），消除排队永久阻塞与 `slot.proc` 数据竞争，移除脏进程盲目重放，子进程环境仅传递白名单变量；`/healthz` 不再阻塞于重任务导出且不泄漏原始 stderr；启动期自动恢复遗留 `running` 任务；
   - 修复 `router.go`「旋转180/270度」「色温提高2000K」「回到上一版」与否定语（如「不要黑白/高调」）误开 Critic 豁免；修复视觉终审 `null` 参数 map 写 panic、`0` 强度被覆盖、工具白名单校验、禁止变体模式自动提交、`solve_baseline` 注入后置区域统计缓解逆光过暗；
   - 修复批量传播反向剥离锚点几何蒙版、强制事务内更新修订与不可变预览键、移除 `auditBatch` 失败误触发传播与前端模拟批量假结果、修复导出未传显式 `recipe` 与偏好作用域覆盖、拆分混合滑块独立状态防止拖动中重建 DOM、停止全局劫持 `Tab`、并将桌面双栏紧凑断点对齐 `>= 1280px` 保证舞台占比恒 `>= 57.5%`。

### Round 4 回归验收结果
- **零补丁 Headless Chrome WebGL2 vs Rust CIEDE2000（18/18 PASS）**：全 14 阶综合 Mean $\Delta E_{00} = \mathbf{0.0145}$、P95 $= \mathbf{0.0429}$、P99 $= \mathbf{0.4043}$（`C02_presence` 从 `0.0553` 降至 `0.0095`）；
- **三端自动化检查**：Rust `cargo fmt` + `clippy -D warnings` + **50/50** 测试通过；Go `go vet` + **11/11** 包测试通过；Web **8/8** 设计门禁（0 违例）+ **23/23** Vitest + `tsc` + `vite build` 通过。

---

## Round 5：v1.2 深度架构、性能与体验全面加固（2026-12-12）

围绕 Round 4 独立评审中沉淀的全部长期工程加固项，并行推进 Rust 渲染引擎、Go 控制面与 SQLite 存储层、前端暗房工作台与 CI 门禁的全链路迭代：

### 核心闭环项
1. **Rust 引擎大内存导出优化与权威 `.cube` 解析（`engine/`）**：
   - 新增 `OwnedRenderMode` 与 `render_linear_pipeline_owned`：单位几何直接原地执行（消除 80MP 导出 `960 MB` 冗余克隆），`render_export` 模式跳过无用的全分辨率 `srgb_f32` Critic 帧，并在 Stage 12a 降噪/锐化/颗粒之前按线性抗锯齿区域均值完成 `max_edge` 降采样，同时解码后立即释放中间缓冲；
   - 新增权威 `validate_cube` RPC 命令并收紧 `parse_cube_bytes` 关键字与列宽解析，消除双端 `.cube` 校验分叉。
2. **Go 控制面事务原子化、数据库层租户强约束与流式上传（`server/` + CI）**：
   - SQLite 全量升级为 `(tenant_id, id)` 复合 `UNIQUE` 与复合外键约束，内置幂等 `migrateCompositeTenantFKs` 迁移路径（迁移前校验零跨租户数据错配，提交前执行 `PRAGMA foreign_key_check` 零违例校验）；
   - 将所有时间戳统一为定宽零填充 UTC RFC3339Nano，修复月末配额顺延基准（`nextMonthlyReset`），为全部 SQL 迭代器补齐 `rows.Err()` 检查；
   - 原子化 Agent 执行全生命周期：`CreateAgentRunWithQuota` 单事务配额预扣 + 创建 run；`FinalizeAgentRun` 单事务完成配额结算、状态落库与携带最新 `quota` 快照的 `done` 事件持久化，提交成功后再唤醒 SSE；`CommitRevisionWithLockCheck` 实现锁检查与提交同事务（遇到并发锁变更返回 `ErrLockChanged` 并基于最新锁自动重试 1 次）；`GetRevisionByOrdinal` 使用 `OFFSET/LIMIT` 突破 100 修订上限；
   - 强化 `recipe/ops.go`：禁止同批补丁混合嵌套路径与点路径写同一规范字段、精确 float 恢复锁定值（移除 `1e-4` 漂移容差）、`ThreeWayMerge` 改为按 `LocalOp.ID` 归并且超 8 层显式标冲突（不再静默截断）、`ComputeDiffChips` 补齐 `geometry.crop`/`flip`/`rotate_90` 与分通道曲线芯片；
   - 流式上传改用带取消上下文与原子临时文件重命名的存储原语，Multipart 大图直接落盘暂存并在落库失败时回滚对象；`.cube` 校验唯一委托 Rust `validate_cube`；沙箱 GC 先删对象成功再删库行避免孤儿文件；
   - 新增全站 `Content-Security-Policy` 响应头，SSE 历史回放升级为 DB 游标分页（broker 仅作轻量唤醒信号）；GitHub Actions CI 新增 `CGO_ENABLED=1 go test -race -count=1 ./...` 竞态检测门禁。
3. **暗房前端配额 HUD、严谨 SSE 与语义级 AST/CSS 门禁（`web/`）**：
   - 升级 `api/client.ts`：严格 SSE JSON 帧解析（移除 EOF 伪造分隔符与损坏帧包装）、断流后带 `Last-Event-ID` 有界 3 次续传、`GET /api/v1/me` 与 `done.quota` 配额解析；
   - 顶栏与 Agent 面板新增零彩度实时配额 HUD（`额度 X / Y`）、Tier 0a「`0 额度`」标识与 `402` 配额耗尽明确引导；
   - 修复旋转 90°/270° 后画幅比例裁切预设（`1:1`/`4:5`/`4:3`/`3:2`/`16:9`/`9:16`）与原图宽高比错位问题（`computeAspectCropRect`）；
   - 批处理墙分离选中边框与 `:focus-visible` 焦点环、离群筛选显式标注锚点固定说明、零偏差进度条宽度修正为 `0%`；
   - 将 `scripts/check-design.mjs` 升级为结构化 CSS 词法/声明解析器（多行 `transition`、顶层 `box-shadow`、严格 6 位等通道灰阶校验且忽略 `#id` 选择器）+ TypeScript AST 遍历器（`ts.createSourceFile` 检查 `<select>` 与可点击 `<div>`/`<span>`，忽略注释/字符串）并补齐 `web/index.html` Emoji 校验。

### Round 5 回归验收结果
- **零补丁 Headless Chrome WebGL2 vs Rust CIEDE2000（18/18 PASS）**：重构 `render_linear_pipeline_owned` 后精度零退化，全 14 阶综合 Mean $\Delta E_{00} = \mathbf{0.0145}$、P95 $= \mathbf{0.0429}$、P99 $= \mathbf{0.4043}$；
- **真实 Headless Chrome 生产模式端到端验证（`APP_ENV=production`）**：核实 `Content-Security-Policy` 响应头生效、20MP 原图流式上传、未登录拦截与 `LoginDialog` 真实提交、WebGL2 舞台渲染及顶栏配额 HUD 展示全链路 **0 CSP 违例 / 0 Console 错误 / 0 HTTP ≥ 400 错误**；
- **三端自动化检查**：Rust `cargo fmt` + `clippy -D warnings` + **53/53** 测试通过；Go `go vet` + **12/12** 包测试通过；Web **8/8** AST/CSS 门禁（0 违例）+ **27/27** Vitest + `tsc` + `vite build` 通过。

---

## Round 6：高感降噪/有机颗粒物理升级、3 方案结构化修复与零输入一键精修（2026-12-12）

针对真实用户使用 Nikon Z 30 ISO 2000 暮色实拍片（`DSC_6810.JPG`）反馈的「青橙色调噪点严重像劣质数码噪点」「3 方案模式输入『你看着办就行』安全中止」「缺少免输入默认自动修图选项」三大线上体验问题，完成全链路第一性根因修复：

### 根因诊断与核心闭环
1. **双端 14 阶感知域保边降噪与有机胶片颗粒升级（Rust `engine/` ↔ WebGL2 `web/`）**：
   - **修复线性光颗粒暗部爆炸**：将 Stage 12c `value_noise_2d` 升级为三次 Hermite 平滑 + 双采样近高斯微团，并在 sRGB 感知亮度域按暗部/高光安全包络（`smoothstep(0.06, 0.32)` 与高光滚落）以亮度比施加无色偏微颗粒，根除暮色暗部线性加法导致的剧烈雪花噪点；
   - **升级 Stage 12a 感知域双边降噪**：色度降噪扩展至半径 3（7×7 可分离加权双边）、亮度降噪升级为 3-pass à-trous（`step = 1, 2, 4`），边缘权统一迁至感知亮度域 $\sqrt{Y}$，兼顾高感天空/暗部除噪与建筑锐利边缘；
   - **修复原分辨率真噪点测量与主动降噪门槛**：`analyze_optical_image` 改为在原片中心 1:1 裁剪区域测量真实传感器 `sigma_luma / sigma_chroma`（不再被 640px 降采样平均抹平）；`solve_baseline` 下调自动降噪触发至 `eff_iso >= 1000`；`Critic v2` 下调高感无降噪告警至 `eff_iso > 2400` 并新增「高感无降噪叠加颗粒」拦截提示；VLM System Prompt 新增第 6 条画质纯净与降噪/颗粒纪律，并过滤全零无效 `local_ops`。
2. **结构化修复 `3 方案`（`variants`）模式**：
   - `ToolsForRoute(RouteVariants)` 彻底移除 `propose_recipe`，仅暴露 `generate_variants` 与 `inspect_history`，从工具层杜绝 VLM 在多方案模式下误调单方案提交；
   - 补充 `RouteVariants` 专属系统提示词与 0 视觉 Token 文本兜底重试（`MaxTotalLLMCalls: 3`, `WallTimeout: 90s`）。
3. **零提示词默认自动修图体验**：
   - 后端 `POST /api/v1/assets/{id}/agent/runs` 允许空 `prompt` 并按 `auto` / `variants` / `reference` / `baseline` 自动注入高质量默认目标；新增 `mode = "baseline"` 及「光学自动纠偏」Tier 0a 规则（直通 Rust `solve_baseline`，**0 LLM Token / 0 额度 / `<1s`** 含自动高感降噪）；
   - 前端主提交按钮不再因空输入禁用，空输入时随模式切换为 **「一键精修」** / **「一键 3 方案」** / **「一键迁移」**；空对话态新增免输入快捷启动区（**「AI 一键自动精修」** + **「光学自动纠偏 · 0 额度」** + **「一键出 3 方案」**），快捷栏置顶一键精修与 0 额度光学纠偏。

### Round 6 回归验收结果
- **零补丁 Headless Chrome WebGL2 vs Rust CIEDE2000（18/18 PASS）**：新 Stage 12a 感知降噪（`C10_denoise` Mean `0.0105` / P99 `0.3744`）与新 Stage 12c 有机颗粒（`C09_usm_grain` Mean `0.0068` / P99 `0.2996`）双端严格同构，全 14 阶综合 Mean $\Delta E_{00} = \mathbf{0.0144}$、P95 $= \mathbf{0.0476}$、P99 $= \mathbf{0.4013}$；
- **三端自动化检查**：Rust `cargo fmt` + `clippy -D warnings` + **58/58** 测试通过；Go `go vet` + **12/12** 包测试通过；Web **8/8** AST/CSS 门禁（0 违例）+ **28/28** Vitest + `tsc` + `vite build` 通过。
