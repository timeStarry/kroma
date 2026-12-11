# Kroma 多角色迭代评审与演进日志（`REVIEW_LOG.md`）

## Round 1：v1.0 方案三方独立预审（2026-12-12）

在编写任何业务代码之前，启动三名独立只读子代理对 `AGENTS.md`、`DESIGN.md`、`docs/ARCHITECTURE.md`、`docs/HARNESS.md` 与 `ops.service.json` 执行蓝方证伪预审。

### 关键收敛项汇总（全部 20 项 P0 已闭环进 v1.1 文档）

1. **产品视角（`pm-reviewer`）**：
   - 商业化错位锐化：聚焦非磨皮刚需的视觉创作者/品牌内容团队与商业前期定调；改按“工作台免费无限 WebGL2 调色 + 高清/批量/`.cube`/`.xmp` 导出变现”计费（Token 仅做内部防刷与 COGS 监控）；
   - 补齐多轮跨版本断裂：新增 `inspect_history` 与 `propose_recipe.base_revision_id`，明确 Tier 0a/0b/1 路由（色偏抱怨与跨版本保留强制升级 VLM）；
   - 修复预算死锁：预执行 `PERCEIVE` 注入上下文、Critic PASS 自动提交、`fast_delta` 设为 `max_total_llm_calls=2`、`standard` 设为 `4`；
   - 补齐批处理与资产沉淀闭环：`POST /batches/{id}/export`、`PATCH /batches/{id}/clusters`、Top 6–9 高清 `3×3` 离群联系表、`custom_looks` 自定义预设与 `33³ .cube` 导出；
   - 首帧体验与多轮成本：参考图/首调 `< 1s` 先经 SSE 推数学首帧至 WebGL2，多轮对话强制折叠历史图片，`.xmp` 诚实标注“Lightroom 兼容参数导出”。

2. **设计视角（`design-reviewer`）**：
   - 修复暗房色准：全部暗房背景/文本改为严格 `R === G === B`（`#0d0d0d`–`#282828`），强调色补齐 `#0d0d0d` AAA 反白墨水，`WARN` 色相移至 `#dfc256`，静止滑块改用中性银灰 `#8c8c8c`；
   - 修复 1280px 挤压与控件重复：4 档响应式断点确保桌面舞台 `≥ 57.5%`，取消画布悬浮遮挡并收口为画布外 `36px` 舞台底条，移动审片用 `100dvh`；
   - 单 WebGL2 上下文铁律：Variant 缩略图用离屏 blit + 大屏 `1/2/3` 瞬切与 `2-Up/3-Up` 对比；
   - 交互可信度：明确「防 AI 覆写锁」+ 输入区「生效锁定条」、防陈旧 Critic 绿标（本地拖动立刻切为 `本地微调中` + WebGL2 实时溢出遥测）、写死 5 大专业暗房控件与 8 条 `check:design` 门禁。

3. **架构视角（`architect-reviewer`）**：
   - 14 阶双端同构数学闭合：**Local Adjustments 前移至 3D LUT 之前**，3D LUT 强制 `sRGB` 域四面体插值（保 `>1.0` 亮度比），WebGL2 强制 `RGBA16F` + `highp` + 安全立方根防 `NaN`；
   - 跨分辨率一致性：`clarity`/`dehaze` 锁死在固定 `256px` 金字塔计算，局部层复用单次低频缓冲，Grain 使用双端一致的 PCG32 `u32/uint` 整数哈希 + 2048px 虚拟网格，Stage 0 统一 EXIF 方向规范化且语义蒙版走逆几何坐标采样；
   - Go↔Rust 稳定性与安全：拆分为 `interactivePool` + `heavyPool`，零 Base64 过 stdio（走 `0700` 临时文件目录），独立排空 `stderr` + 脏 worker 必杀重建；补齐上传解压炸弹拦截、`.cube` 尺寸上限、时间分桶 HMAC 签名、DSN 连接级 SQLite PRAGMA、配额原子预扣与 Fetch SSE Header 鉴权；
   - Critic v2 规则与 `ops.service.json` 端口对齐：全部 Critic 基于 Stage 14 sRGB 相对原片增量判定，豁免标记由 Go 侧确定性控制，Docker Compose 仅映射 `127.0.0.1:18092` 与 `100.99.0.5:18092`。

---

*(后续每轮实现、Benchmark 实测与 QA/多角色复审结果将继续追加于本日志。)*
