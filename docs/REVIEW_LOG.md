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
