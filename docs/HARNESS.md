# Kroma Agent Harness 与工具体系设计规范（`HARNESS.md` · v1.1）

> 经产品、设计、架构三方红蓝对抗评审修订：修复预算死锁、补齐跨版本历史与多轮色偏归因、锁校验前移至内核不可绕过、重算 Critic 相对增量规则、完善多图批量抽检与视觉上下文折叠。

---

## 一、核心设计不变量（5 条铁律）

1. **Deterministic-First & Pre-Injected Perceive**：在 LLM Call 1 之前，由 Go Harness 确定性预执行光学诊断、语义区域统计、基础物理纠偏摘要、当前配方、生效锁表、最近 5 个历史 Revision 摘要及审美记忆卡注入上下文——直接消灭 1 整轮无效工具往返。
2. **Semantic Grounding（语义锚定）**：局部调色面向命名语义区域（`sky`, `skin`, `subject`, `foliage`, `background`, `subject - skin`）并附带独立光学统计与置信度 `confidence`。
3. **Server-Enforced Field Locks & Sandbox-First**：防 AI 覆写锁（硬锁定字段 + 软保护用户近期手调字段）在 `propose_recipe` **渲染之前由 Go 服务端强制拦截**，绝不作为可选参数交给 LLM；Critic 与 VLM 审查的永远是尊重锁定后的真实最终画面。
4. **Tiered Cost & Latency Routing（四级路由）**：
   - **Tier 0a（0 LLM Token，`< 50ms` 本地确定性直通）**：撤回、复位、切回某历史版本、去掉颗粒、明确单维量化指令（如“曝光 +0.3 / 色温 5600K / 换富士经典负片”）——不调用任何外部模型；
   - **Tier 0b（`fast_delta`，0 视觉 Token，轻量文本模型）**：明确单维/单区域语义增减（如“天空再压暗一点”、“对比度稍微柔和一点”），**严禁把色偏抱怨（“太黄/发绿/脏”）或跨版本复合要求分入 Tier 0b**；
   - **Tier 1（`standard / reference / variants`，有界 VLM ≤ 2 次视觉调用）**：首次定调、色偏归因纠偏、跨版本保留特征（如“去黄但保留第一版通透感”）、参考图高保真迁移、多方案盲选；
   - **Tier 2（批处理摊销）**：聚类 → 锚点精修 → 纯 Rust 自适应传播（含逐图语义重绑定）→ Top 6–9 高清 `3×3` 离群联系表 1 次 VLM 抽检。
5. **Progressive Preview + Multi-Turn Vision Context Folding**：首次定调与参考图迁移 `< 1s` 先经 SSE `preview_candidate` 推送确定性数学候选到 WebGL2 舞台；多轮会话历史一律剥离旧轮次图片，仅保留最新 1 张渲染图 + 历史文本 `summary/diff_chips`，把单图全会话 COGS 压至 `< ¥0.10`。

---

## 二、修正后的有界状态机与预算表

```text
INIT (绑定 base_revision_id，原子预扣配额)
 └─► PRE_PERCEIVE (Rust: 光学诊断 + 语义区域统计 + 最近5版历史摘要 + 租户偏好卡)
      └─► ROUTE
           ├─[Tier 0a: 确定性直通]───► APPLY_RULE ──► CRITIC ──► AUTO_COMMIT ──► DONE
           ├─[Tier 0b: fast_delta]──► FAST_TEXT_CALL (0 图 Token) ──► CRITIC
           ├─[Tier 1: standard/ref]─► (可选 <1s SSE 推数学首帧) ──► VLM_PLAN (Vision #1) ──► CRITIC
           ├─[Tier 1: variants]─────► VLM_VARIANTS (Vision #1, 产出2-3组配方) ──► CRITIC_ALL ──► AWAITING_SELECTION
           └─[Tier 2: batch_audit]──► CLUSTER ─► ANCHOR ─► PROPAGATE ─► TOP9_3x3_SHEET ─► VLM_AUDIT (Vision #1) ─► DONE

CRITIC (Rust 物理门禁 < 30ms, 0 Token)
 ├─[PASS 且无需视觉复核]────────► AUTO_COMMIT_OR_3WAY_MERGE ──► DONE
 ├─[PASS 且需视觉复核 (ref/复杂)]► VLM_VISUAL_VERIFY (Vision #2, 返回 approve 或至多 1 次 refine)
 │                                ├─ approve ──► AUTO_COMMIT_OR_3WAY_MERGE ──► DONE
 │                                └─ refine  ──► APPLY_SANDBOX ──► CRITIC_FINAL ──► PASS/WARN? COMMIT : SAFE_ABORT
 ├─[WARN/FAIL 且 repairs_left>0]► REPAIR (先纯文本数值反馈，0图Token；仍FAIL才用对比图) ──► CRITIC
 └─[预算耗尽]───────────────────► 存在非 FAIL 候选? 选最高分 COMMIT : FAILED_SAFE_ABORT (只读草稿不污染 DAG)
```

| 运行模式 | `max_vlm_vision_calls` | `max_total_llm_calls` | `max_tool_steps` | 终态策略 | `wall_timeout` |
| :--- | :---: | :---: | :---: | :--- | :---: |
| `rule_fast` (Tier 0a) | `0` | `0` | `1` | 自动提交 | `2s` |
| `fast_delta` (Tier 0b) | `0` | `2`（1 次生成 + 1 次纯文本修复） | `3` | Critic PASS 自动提交 | `10s` |
| `standard` (Tier 1) | `2` | `4`（含可选修补与终审） | `6` | 自动提交或 `FAILED_SAFE_ABORT` | `25s` |
| `variants` (Tier 1) | `1` | `2` | `3` | `AWAITING_SELECTION`（不污染 DAG） | `20s` |
| `reference` (Tier 1) | `2` | `4` | `7` | 自动提交或 `FAILED_SAFE_ABORT` | `30s` |
| `batch_audit` (Tier 2) | `1` / 批 | `2` / 批 | `4` | 仅修补 Top 6–9 离群帧 | `30s`（仅限 VLM 抽检步） |

> **并发三向合并**：提交时核对 `expected_head_revision_id`；若 Agent 运行期间用户在 WebGL2 手工微调产生了新 Head，无字段冲突则字段级三向合并并重跑 30ms Critic，有冲突则落为平行分支并通过 SSE `conflict` 通知用户一键选择。

---

## 三、渐进暴露工具集（共 9 个正交工具，单图基础模式仅挂载 5 个标 `*` 工具）

> 注：单图基础诊断由 `PRE_PERCEIVE` 自动注入，**不占用 LLM 工具调用**；`taste_memory` 写操作移出 Agent 工具集（仅通过前端确认胶囊调用 `PUT /api/v1/taste`，防提示词注入投毒）；提交由 Go Harness 在 Critic 通过后自动收口或由 `propose_recipe(finalize=true)` 合并完成，减少冗余往返。

### 1. 历史与参考感知
1. **`inspect_history`* `{ revision_ids?: string[] }`**
   - 读取指定历史 Revision 的精确参数配方、意图标签与与当前版的 `recipe_diff`（解决“保留第一版的通透感，同时压掉现在的黄偏”跨版本诉求）。
2. **`extract_style_ref` `{ ref_asset_id }`** *(仅参考图模式挂载)*
   - 解耦参考图风格指纹（黑场抬升、对比形态、三区 OKLab 色偏、非肤色主色相偏置、颗粒度）及 Top-3 近似 Look。
3. **`cluster_batch` `{ batch_id }`** *(仅批处理模式挂载)*
   - 返回批次光照聚类、锚点推荐与组内 EV/WB 方差。

### 2. 确定性数学求解
4. **`solve_baseline`* `{ style: "natural"|"vivid"|"portrait", strength: 0..100 }`**
   - 运行 Rust 光学确定性防溢出纠偏基底求解，返回 `candidate_id` 与诊断摘要。
5. **`search_looks`* `{ query, mood_tags?: string[], include_custom?: true, limit?: 5 }`**
   - 混合检索平台内置精选 3D LUT（胶片/编辑感）与租户自定义 Look 库。
6. **`fit_reference_transfer` `{ ref_asset_id, strength: 0..65 }`** *(仅参考图模式挂载)*
   - 执行**语义感知 + 肤色保护锁**的统计迁移求解（默认强度上限 `0.65` 防止跨构图染色），产出 80 分初始候选 `candidate_id`。

### 3. 沙箱调色与批传播
7. **`propose_recipe`* `{ base_revision_id?, base_candidate_id?, mode: "patch"|"delta", recipe_ops, local_ops?, render_compare?: "none"|"before_after"|"triptych", summary, finalize?: boolean }`**
   - 核心沙箱写入工具；Go 服务端强制覆盖会话 `asset_id` 与 `tenant_id`，并在渲染前**无条件过滤 `locked_fields`**；
   - 必返 **Diagnostic Receipt**：`{ candidate_id, critic: { verdict, score, checks[] }, region_after_stats, blocked_locked_fields[], clamped_fields[], diff_chips[], compare_image? }`；
   - 若 `finalize: true` 且 Critic 为 `PASS/WARN`（无 `FAIL` 且无待视觉终审），Harness 直接提交为新 Revision 结束本轮，零额外往返。
8. **`generate_variants`* `{ variants: [{ label, style_hint, mode, recipe_ops, local_ops? }] }`**（2–3 组）
   - 并行执行物理门禁并返回 2–3 组候选配方（前端 WebGL2 本地零延迟渲染缩略与大屏盲选），状态机挂起至 `AWAITING_SELECTION`。
9. **`propagate_anchor` `{ batch_id, cluster_id, anchor_revision_id, adapt_exposure?: true, adapt_wb?: true, rebind_regions?: true }`** *(仅批处理模式挂载)*
   - 自适应传播锚点审美状态至整组（自动重绑定语义蒙版，几何坐标光效仅按主体质心重锚或提示跳过），返回组内一致性指标、Top 6–9 离群 `outlier_asset_ids` 及高清 `3×3` 联系表。

---

## 四、确定性物理门禁（Critic v2）精确数学规则

全部指标统一在 **Stage 14 sRGB `f32` 输出**上计算，并与原片（Before）对比**相对增量**；豁免标记仅由 Go Harness 根据用户明确意图或单色 LUT 元数据下发，**禁止 LLM 自行传参豁免**：

| 检查项 | 精确指标与阈值（均含原片基线保护） | 豁免条件（Go 侧判定） |
| :--- | :--- | :--- |
| **`highlight_clip`** | 像素任一通道 $\ge 0.992$ 占比；增量 `> 1.8%` → `WARN`；增量 `> 4.5%` 或 `(after > 12% && after > before + 0.5%)` → `FAIL` | 明确高调/日系过曝意图 |
| **`shadow_crush`** | `sRGB luma < 0.02`（约 `5/255`）占比；增量 `> 5.0%` → `WARN`；增量 `> 12.0%` 且 `after > before + 1.0%` → `FAIL` | 明确暗调情绪意图 |
| **`skin_locus`** | 仅当 `skin` 面积 $\ge 1.5\%$ 且 `mean_chroma >= 0.025` 时启用；以向量加权平均计算 OKLab 色相（防 `0°/360°` 跳变）：色相偏移 `> 12°` 或 `chroma > 0.105` → `WARN`；严重绿/品红（`hue < 8°` 或 `hue > 72°`）或过饱和（`chroma > 0.135`）→ `FAIL` | 黑白/单色 LUT 或霓虹赛博意图 |
| **`gamut_oversat`** | 高饱和且单通道饱和截断占比：`> 2.5%` → `WARN`；`> 6.5%` → `FAIL` | — |
| **`shadow_noise`** | 有 EXIF ISO 时按 `iso * 2^(max(0,ev) + max(0,max_local_ev) + max(0,shadows/55)) > 6400` 且未降噪 → `WARN`；无 EXIF 时退化为暗部平坦区 HH1 MAD 增幅检查 | — |
| **`mask_halo`** | 实测蒙版过渡带（`0.1 < alpha < 0.9`）相对内/外缘的亮度跳变梯度增量超阈值 → `WARN` | — |

---

## 五、离线与在线评测体系（`kroma-bench`）

支持真实多模态 API 多轮消融基准测试（结果归档 `docs/BENCHMARK.md`）：
- **A 组（Naive VLM）**：仅原图 + 原始参数 JSON，无区域光学诊断、无数学基底、无物理 Critic；
- **B 组（Kroma Harness v1.1）**：完整 Pre-Perceive + 数学求解器 + 语义蒙版 + 物理 Critic + 有界修复；
- **核心量化指标**：Critic 一次通过率、Critic 均分、端到端耗时、总 Token 与估算单图成本（COGS）、多轮锁定模块零误覆写率、异构视觉裁判匿名 A/B 盲评胜率、批处理组内亮度/色温标准差收敛比。
