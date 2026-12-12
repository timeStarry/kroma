/**
 * Lighting-Clustered Batch Consistency Lightbox Wall (`DESIGN.md` Section 3.5 · R2 Upgraded)
 * - Distinguishes single-click selection from double-click entering Single Darkroom
 * - Wires real Batch Audit (`POST /api/v1/batches/{id}/audit`) for Top-9 outlier repair
 * - Wires real Async Batch ZIP Export with progress bar & download trigger
 */
import { createSignal, For, Show } from "solid-js";
import type { BatchAssetCard, BatchState, ExportJobStatus } from "../api/client";
import {
  AlertHexIcon,
  CheckCircleIcon,
  DownloadIcon,
  EyeIcon,
  PinIcon,
  ResetIcon,
  SparkleIcon,
} from "./Icons";

export type BatchFilterMode = "all" | "outliers" | "by_deviation";

export interface BatchWallProps {
  batch: BatchState | null;
  busy: boolean;
  exportJob: ExportJobStatus | null;
  onRecluster: () => void;
  onSetAnchor: (clusterId: string, assetId: string) => void;
  onPropagateCluster: (clusterId: string) => void;
  onAuditBatch: () => void;
  onBatchExport: () => void;
  onDownloadExportZip: (url: string, filename: string) => void;
  onOpenAssetInDarkroom: (assetId: string) => void;
}

export function BatchWall(props: BatchWallProps) {
  const [filter, setFilter] = createSignal<BatchFilterMode>("all");
  const [selectedAssetId, setSelectedAssetId] = createSignal<string | null>(null);

  const filterCards = (items: readonly BatchAssetCard[]): BatchAssetCard[] => {
    let list = [...items];
    if (filter() === "outliers") {
      list = list.filter((c) => c.is_outlier || c.is_anchor);
    } else if (filter() === "by_deviation") {
      list.sort((a, b) => b.deviation_score - a.deviation_score);
    }
    return list;
  };

  const totalCount = () =>
    (props.batch?.clusters ?? []).reduce((acc, c) => acc + c.items.length, 0);
  const outlierCount = () =>
    (props.batch?.clusters ?? []).reduce(
      (acc, c) => acc + c.items.filter((i) => i.is_outlier).length,
      0,
    );

  return (
    <section class="kr-batch-wall" aria-label="批量一致性灯箱墙">
      {/* Top Action & Filter Toolbar */}
      <div class="kr-batch-toolbar">
        <div class="kr-batch-toolbar-left">
          <div class="kr-segmented" role="tablist" aria-label="批量筛选">
            <button
              type="button"
              role="tab"
              class="kr-seg-btn"
              classList={{ "is-active": filter() === "all" }}
              aria-selected={filter() === "all"}
              onClick={() => setFilter("all")}
            >
              全部 ({totalCount()})
            </button>
            <button
              type="button"
              role="tab"
              class="kr-seg-btn"
              classList={{ "is-active": filter() === "outliers" }}
              aria-selected={filter() === "outliers"}
              onClick={() => setFilter("outliers")}
            >
              仅看离群 ({outlierCount()})
            </button>
            <button
              type="button"
              role="tab"
              class="kr-seg-btn"
              classList={{ "is-active": filter() === "by_deviation" }}
              aria-selected={filter() === "by_deviation"}
              onClick={() => setFilter("by_deviation")}
            >
              按偏差排序
            </button>
          </div>
          <Show when={filter() === "outliers"}>
            <span class="kr-anchor-pinned-note">已固定保留每组锚点作对照</span>
          </Show>
        </div>

        <div class="kr-batch-toolbar-right">
          <button
            type="button"
            class="kr-control-btn"
            disabled={props.busy}
            onClick={props.onRecluster}
          >
            <ResetIcon size={13} />
            <span>重新光照聚类</span>
          </button>
          <button
            type="button"
            class="kr-control-btn"
            disabled={props.busy || totalCount() === 0}
            onClick={props.onAuditBatch}
            title="使用 VLM 抽检 Top-9 离群帧 3×3 联系表并自动修补"
          >
            <EyeIcon size={13} />
            <span>AI 抽检并修补 Top-9 离群帧</span>
          </button>
          <button
            type="button"
            class="kr-primary-btn"
            disabled={props.busy || totalCount() === 0}
            onClick={props.onBatchExport}
          >
            <DownloadIcon size={14} />
            <span>
              {props.exportJob?.status === "running"
                ? `打包中 (${props.exportJob.done_items}/${props.exportJob.total_items})`
                : "批量导出 ZIP"}
            </span>
          </button>
        </div>
      </div>

      {/* Audit Summary / Export Job Status Strip */}
      <Show when={props.batch?.audit_summary || props.exportJob}>
        <div class="kr-batch-status-banner">
          <Show when={props.batch?.audit_summary}>
            <span class="kr-batch-audit-text">视觉抽检结论：{props.batch!.audit_summary}</span>
          </Show>
          <Show when={props.exportJob}>
            {(job) => (
              <div class="kr-batch-job-pill">
                <span class="kr-num">
                  {job().status === "running"
                    ? `批量导出进行中 ${job().done_items}/${job().total_items}`
                    : job().status === "done"
                      ? `已生成 ${job().output_filename}`
                      : `导出失败：${job().error_msg ?? "未知错误"}`}
                </span>
                <Show when={job().status === "done" && job().download_url}>
                  <button
                    type="button"
                    class="kr-primary-btn kr-btn-xs"
                    onClick={() =>
                      props.onDownloadExportZip(job().download_url!, job().output_filename)
                    }
                  >
                    下载 ZIP
                  </button>
                </Show>
              </div>
            )}
          </Show>
        </div>
      </Show>

      {/* Clustered Lightbox Canvas */}
      <div class="kr-batch-scroll">
        <Show
          when={props.batch && props.batch.clusters.length > 0}
          fallback={
            <div class="kr-batch-empty">
              <div class="kr-empty-title">暂无批量灯箱组</div>
              <p class="kr-empty-desc">
                导入多张照片或加载 3 张内置样片后，系统将按光照 EV 与色温自动聚类并标出锚点帧。
              </p>
              <button type="button" class="kr-primary-btn" onClick={props.onRecluster}>
                生成光照聚类灯箱
              </button>
            </div>
          }
        >
          <For each={props.batch!.clusters}>
            {(cluster) => {
              const cards = () => filterCards(cluster.items);
              return (
                <div class="kr-cluster-section">
                  <div class="kr-cluster-head">
                    <div class="kr-cluster-info">
                      <h3 class="kr-cluster-title">{cluster.label}</h3>
                      <span class="kr-cluster-metrics kr-num">
                        {cluster.items.length} 张 · EV σ {cluster.ev_std.toFixed(2)} · CCT σ{" "}
                        {Math.round(cluster.cct_std)}K
                      </span>
                    </div>
                    <button
                      type="button"
                      class="kr-control-btn"
                      disabled={props.busy}
                      onClick={() => props.onPropagateCluster(cluster.cluster_id)}
                    >
                      <SparkleIcon size={13} />
                      <span>向本组传播锚点风格</span>
                    </button>
                  </div>

                  <div class="kr-batch-grid">
                    <For each={cards()}>
                      {(card) => {
                        const devPct = () =>
                          card.deviation_score <= 0
                            ? 0
                            : Math.min(100, Math.max(2, Math.round(card.deviation_score * 100)));
                        const isSelected = () => selectedAssetId() === card.asset_id;
                        return (
                          <article
                            class="kr-batch-card"
                            classList={{
                              "is-anchor": card.is_anchor,
                              "is-outlier": card.is_outlier,
                              "is-selected": isSelected(),
                            }}
                          >
                            <button
                              type="button"
                              class="kr-batch-thumb-btn"
                              aria-pressed={isSelected()}
                              onClick={() => setSelectedAssetId(card.asset_id)}
                              onDblClick={() => props.onOpenAssetInDarkroom(card.asset_id)}
                              title="单击选中卡片，双击进入单图暗房精修"
                            >
                              <img
                                src={card.thumb_url}
                                alt={card.filename}
                                class="kr-batch-thumb"
                              />
                              <Show when={card.is_anchor}>
                                <span class="kr-anchor-badge">
                                  <PinIcon size={11} />
                                  <span>{filter() === "outliers" ? "锚点固定显示" : "锚点"}</span>
                                </span>
                              </Show>
                            </button>

                            <div class="kr-batch-card-foot">
                              <div class="kr-batch-card-top">
                                <span class="kr-batch-filename kr-truncate">{card.filename}</span>
                                <span
                                  class="kr-batch-status"
                                  classList={{
                                    "is-outlier": card.is_outlier,
                                    "is-inlier": !card.is_outlier,
                                  }}
                                >
                                  <Show
                                    when={card.is_outlier}
                                    fallback={<CheckCircleIcon size={12} />}
                                  >
                                    <AlertHexIcon size={12} />
                                  </Show>
                                  <span>{card.is_outlier ? "离群" : "一致"}</span>
                                </span>
                              </div>

                              <div class="kr-batch-telemetry kr-num">
                                <span>
                                  ΔEV {card.delta_ev >= 0 ? "+" : ""}
                                  {card.delta_ev.toFixed(2)}
                                </span>
                                <span>
                                  ΔCCT {card.delta_cct >= 0 ? "+" : ""}
                                  {Math.round(card.delta_cct)}K
                                </span>
                              </div>
                              <div class="kr-dev-track" aria-hidden="true">
                                <div
                                  class="kr-dev-fill"
                                  classList={{ "is-outlier": card.is_outlier }}
                                  style={{ width: `${devPct()}%` }}
                                />
                              </div>

                              <div class="kr-batch-card-acts">
                                <Show when={!card.is_anchor}>
                                  <button
                                    type="button"
                                    class="kr-mini-btn"
                                    disabled={props.busy}
                                    onClick={() =>
                                      props.onSetAnchor(cluster.cluster_id, card.asset_id)
                                    }
                                  >
                                    设为锚点
                                  </button>
                                </Show>
                                <button
                                  type="button"
                                  class="kr-mini-btn"
                                  onClick={() => props.onOpenAssetInDarkroom(card.asset_id)}
                                >
                                  单图精修
                                </button>
                              </div>
                            </div>
                          </article>
                        );
                      }}
                    </For>
                  </div>
                </div>
              );
            }}
          </For>
        </Show>
      </div>
    </section>
  );
}
