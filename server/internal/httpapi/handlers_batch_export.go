package httpapi

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"kroma/server/internal/engine"
	"kroma/server/internal/recipe"
	"kroma/server/internal/storage"
	"kroma/server/internal/store"
)

// --- Single Asset Export (JPEG / PNG / XMP / 33^3 .cube / JSON) ---

func (s *Server) handleExportAsset(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	assetID := r.PathValue("id")
	var req struct {
		RevisionID   string `json:"revision_id"`
		Format       string `json:"format"` // jpeg | png | xmp | cube | json
		Quality      int    `json:"quality"`
		MaxEdge      int    `json:"max_edge"`
		ColorSpace   string `json:"color_space"` // srgb | display_p3 | adobe_rgb
		PreserveExif *bool  `json:"preserve_exif"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	format := strings.ToLower(strings.TrimSpace(req.Format))
	if format == "" {
		format = "jpeg"
	}
	switch format {
	case "jpeg", "png", "xmp", "cube", "json":
	default:
		writeError(w, http.StatusBadRequest, "unsupported format; allowed: jpeg, png, xmp, cube, json")
		return
	}
	if req.Quality <= 0 || req.Quality > 100 {
		req.Quality = 95
	}
	if req.ColorSpace == "" {
		req.ColorSpace = "srgb"
	}
	preserveExif := true
	if req.PreserveExif != nil {
		preserveExif = *req.PreserveExif
	}

	asset, err := s.store.GetAsset(r.Context(), p.TenantID, assetID)
	if err != nil {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	revID := req.RevisionID
	if revID == "" {
		revID = asset.HeadRevisionID
	}
	rev, err := s.store.GetRevision(r.Context(), p.TenantID, revID)
	if err != nil || rev.AssetID != asset.ID {
		writeError(w, http.StatusNotFound, "revision not found")
		return
	}
	rec, err := recipe.Parse([]byte(rev.RecipeJSON))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "corrupt recipe json")
		return
	}

	jobID := "exp_" + uuid.NewString()[:12]
	baseName := strings.TrimSuffix(asset.Filename, filepath.Ext(asset.Filename))
	ext := "." + format
	if format == "jpeg" {
		ext = ".jpg"
	}
	outFilename := baseName + "_kroma" + ext
	outKey := storage.TenantKey(p.TenantID, "exports", jobID, outFilename)

	meta := map[string]any{"format": format, "revision_id": rev.ID}
	var outBytes int64

	scratchRoot := filepath.Join(s.cfg.DataDir, "scratch")
	err = engine.WithScratchDir(scratchRoot, func(dir string) error {
		outPath := filepath.Join(dir, outFilename)
		customLUTPath := s.stageCustomLUTForRecipe(r.Context(), p.TenantID, rec, dir)

		switch format {
		case "json":
			b, _ := json.MarshalIndent(rec, "", "  ")
			outBytes, err = s.storage.PutBytes(r.Context(), p.TenantID, outKey, b)
			return err
		case "xmp":
			res, err := s.engine.ExportXMP(r.Context(), engine.ExportXMPParams{
				Recipe:  rec,
				OutPath: outPath,
			})
			if err != nil {
				return err
			}
			meta["mapped_sections"] = res.MappedSections
			meta["unmapped_notes"] = res.UnmappedNotes
			outBytes, err = s.storage.PutFile(r.Context(), p.TenantID, outKey, outPath)
			return err
		case "cube":
			res, err := s.engine.ExportCube(r.Context(), engine.ExportCubeParams{
				Recipe:        rec,
				CustomLUTPath: customLUTPath,
				Size:          33,
				Title:         baseName + " Kroma Look",
				OutPath:       outPath,
			})
			if err != nil {
				return err
			}
			meta["lut_size"] = res.Size
			outBytes, err = s.storage.PutFile(r.Context(), p.TenantID, outKey, outPath)
			return err
		default: // jpeg | png
			srcLocal := filepath.Join(dir, "src"+filepath.Ext(asset.SrcKey))
			srcKey := asset.SrcKey
			if srcKey == "" {
				srcKey = asset.WorkKey
			}
			if err := s.storage.CopyToPath(r.Context(), p.TenantID, srcKey, srcLocal); err != nil {
				return err
			}
			masksDir := s.stageMasksForAsset(r.Context(), p.TenantID, asset, dir)
			res, err := s.engine.RenderExport(r.Context(), engine.RenderExportParams{
				SrcPath:       srcLocal,
				MasksDir:      masksDir,
				Recipe:        rec,
				CustomLUTPath: customLUTPath,
				OutPath:       outPath,
				Format:        format,
				Quality:       req.Quality,
				MaxEdge:       req.MaxEdge,
				ColorSpace:    req.ColorSpace,
				PreserveExif:  preserveExif,
			})
			if err != nil {
				return err
			}
			meta["width"] = res.Width
			meta["height"] = res.Height
			meta["render_ms"] = res.RenderMs
			outBytes, err = s.storage.PutFile(r.Context(), p.TenantID, outKey, outPath)
			return err
		}
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	metaJSON, _ := json.Marshal(meta)
	job, err := s.store.CreateExportJob(r.Context(), store.ExportJob{
		ID:             jobID,
		TenantID:       p.TenantID,
		ProjectID:      asset.ProjectID,
		AssetID:        asset.ID,
		Format:         format,
		Status:         "done",
		TotalItems:     1,
		DoneItems:      1,
		OutputKey:      outKey,
		OutputFilename: outFilename,
		Bytes:          outBytes,
		MetaJSON:       string(metaJSON),
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"export":       job,
		"meta":         meta,
		"download_url": s.signMediaURL(p.TenantID, outKey, "export"),
	})
}

// --- Batch Clustering, Propagation, Audit & Async ZIP Export ---

func (s *Server) handleClusterBatch(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	projectID := r.PathValue("id")
	if _, err := s.store.GetProject(r.Context(), p.TenantID, projectID); err != nil {
		writeError(w, http.StatusNotFound, "project not found")
		return
	}
	var req struct {
		Name        string   `json:"name"`
		AssetIDs    []string `json:"asset_ids"`
		MaxClusters int      `json:"max_clusters"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)

	assets, err := s.store.ListAssetsByProject(r.Context(), p.TenantID, projectID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if len(req.AssetIDs) > 0 {
		allow := make(map[string]bool, len(req.AssetIDs))
		for _, id := range req.AssetIDs {
			allow[id] = true
		}
		filtered := make([]store.Asset, 0, len(req.AssetIDs))
		for _, a := range assets {
			if allow[a.ID] {
				filtered = append(filtered, a)
			}
		}
		assets = filtered
	}
	if len(assets) == 0 {
		writeError(w, http.StatusBadRequest, "no assets available to cluster")
		return
	}

	scratchRoot := filepath.Join(s.cfg.DataDir, "scratch")
	var clusterRes *engine.ClusterBatchResult
	err = engine.WithScratchDir(scratchRoot, func(dir string) error {
		items := make([]engine.ClusterBatchItem, 0, len(assets))
		for _, a := range assets {
			key := a.ThumbKey
			if key == "" {
				key = a.WorkKey
			}
			localThumb := filepath.Join(dir, a.ID+".jpg")
			if err := s.storage.CopyToPath(r.Context(), p.TenantID, key, localThumb); err != nil {
				return err
			}
			var exif engine.OpticalExif
			_ = json.Unmarshal([]byte(a.ExifJSON), &exif)
			items = append(items, engine.ClusterBatchItem{
				AssetID:   a.ID,
				ThumbPath: localThumb,
				Exif:      &exif,
			})
		}
		var cerr error
		clusterRes, cerr = s.engine.ClusterBatch(r.Context(), engine.ClusterBatchParams{
			Items:       items,
			MaxClusters: req.MaxClusters,
		})
		return cerr
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	clustersJSON, _ := json.Marshal(clusterRes.Clusters)
	var batchItems []store.BatchItem
	for _, cl := range clusterRes.Clusters {
		for _, aid := range cl.AssetIDs {
			batchItems = append(batchItems, store.BatchItem{
				AssetID:   aid,
				ClusterID: cl.ClusterID,
				IsAnchor:  aid == cl.AnchorAssetID,
				Status:    "clustered",
			})
		}
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = "批量一致性组"
	}
	batch, savedItems, err := s.store.CreateBatchWithItems(r.Context(), store.Batch{
		TenantID:     p.TenantID,
		ProjectID:    projectID,
		Name:         name,
		Status:       "clustered",
		ClustersJSON: string(clustersJSON),
	}, batchItems)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"batch":    batch,
		"clusters": clusterRes.Clusters,
		"items":    savedItems,
	})
}

func (s *Server) handleGetBatch(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	batch, items, err := s.store.GetBatch(r.Context(), p.TenantID, r.PathValue("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "batch not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var clusters []engine.BatchCluster
	_ = json.Unmarshal([]byte(batch.ClustersJSON), &clusters)

	itemViews := make([]map[string]any, 0, len(items))
	for _, it := range items {
		var crit any
		_ = json.Unmarshal([]byte(it.CriticJSON), &crit)
		previewURL := s.signMediaURL(p.TenantID, it.PreviewKey, "batch_preview")
		if previewURL == "" {
			if a, err := s.store.GetAsset(r.Context(), p.TenantID, it.AssetID); err == nil {
				previewURL = s.signMediaURL(p.TenantID, a.ThumbKey, "thumb")
			}
		}
		itemViews = append(itemViews, map[string]any{
			"id":                  it.ID,
			"asset_id":            it.AssetID,
			"cluster_id":          it.ClusterID,
			"is_anchor":           it.IsAnchor,
			"anchor_revision_id":  it.AnchorRevisionID,
			"applied_revision_id": it.AppliedRevisionID,
			"delta_ev":            it.DeltaEV,
			"delta_cct":           it.DeltaCCT,
			"deviation_score":     it.DeviationScore,
			"is_outlier":          it.IsOutlier,
			"preview_url":         previewURL,
			"critic":              crit,
			"status":              it.Status,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"batch":    batch,
		"clusters": clusters,
		"items":    itemViews,
	})
}

func (s *Server) handlePatchBatchClusters(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	batchID := r.PathValue("id")
	var req struct {
		Clusters []engine.BatchCluster `json:"clusters"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	clustersJSON, _ := json.Marshal(req.Clusters)
	var updates []store.BatchItem
	for _, cl := range req.Clusters {
		for _, aid := range cl.AssetIDs {
			updates = append(updates, store.BatchItem{
				AssetID:   aid,
				ClusterID: cl.ClusterID,
				IsAnchor:  aid == cl.AnchorAssetID,
			})
		}
	}
	if err := s.store.UpdateBatchClusters(r.Context(), p.TenantID, batchID, string(clustersJSON), updates); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "batch not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "clusters": req.Clusters})
}

func (s *Server) handlePropagateBatch(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	batchID := r.PathValue("id")
	var req struct {
		ClusterID        string `json:"cluster_id"`
		AnchorAssetID    string `json:"anchor_asset_id"`
		AnchorRevisionID string `json:"anchor_revision_id"`
		AdaptExposure    *bool  `json:"adapt_exposure"`
		AdaptWB          *bool  `json:"adapt_wb"`
		RebindRegions    *bool  `json:"rebind_regions"`
		RunAudit         bool   `json:"run_audit"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req)
	adaptEV := req.AdaptExposure == nil || *req.AdaptExposure
	adaptWB := req.AdaptWB == nil || *req.AdaptWB
	rebindRegions := req.RebindRegions == nil || *req.RebindRegions

	_, items, err := s.store.GetBatch(r.Context(), p.TenantID, batchID)
	if err != nil {
		writeError(w, http.StatusNotFound, "batch not found")
		return
	}

	// Determine cluster & anchor
	var clusterItems []store.BatchItem
	anchorAssetID := req.AnchorAssetID
	for _, it := range items {
		if req.ClusterID != "" && it.ClusterID != req.ClusterID {
			continue
		}
		clusterItems = append(clusterItems, it)
		if anchorAssetID == "" && it.IsAnchor {
			anchorAssetID = it.AssetID
		}
	}
	if len(clusterItems) == 0 {
		writeError(w, http.StatusBadRequest, "no batch items matched cluster")
		return
	}
	if anchorAssetID == "" {
		anchorAssetID = clusterItems[0].AssetID
	}

	anchorAsset, err := s.store.GetAsset(r.Context(), p.TenantID, anchorAssetID)
	if err != nil {
		writeError(w, http.StatusNotFound, "anchor asset not found")
		return
	}
	anchorRevID := req.AnchorRevisionID
	if anchorRevID == "" {
		anchorRevID = anchorAsset.HeadRevisionID
	}
	anchorRev, err := s.store.GetRevision(r.Context(), p.TenantID, anchorRevID)
	if err != nil {
		writeError(w, http.StatusNotFound, "anchor revision not found")
		return
	}
	anchorRecipe, _ := recipe.Parse([]byte(anchorRev.RecipeJSON))

	scratchRoot := filepath.Join(s.cfg.DataDir, "scratch")
	var propRes *engine.PropagateAnchorResult
	var outliers []store.BatchItem

	err = engine.WithScratchDir(scratchRoot, func(dir string) error {
		anchorWork := filepath.Join(dir, "anchor_work.jpg")
		if err := s.storage.CopyToPath(r.Context(), p.TenantID, anchorAsset.WorkKey, anchorWork); err != nil {
			return err
		}
		targets := make([]engine.PropagateTarget, 0, len(clusterItems))
		previewPaths := make(map[string]string)
		for _, it := range clusterItems {
			a, err := s.store.GetAsset(r.Context(), p.TenantID, it.AssetID)
			if err != nil {
				continue
			}
			wPath := filepath.Join(dir, a.ID+"_work.jpg")
			if err := s.storage.CopyToPath(r.Context(), p.TenantID, a.WorkKey, wPath); err != nil {
				continue
			}
			mDir := s.stageMasksForAsset(r.Context(), p.TenantID, a, filepath.Join(dir, a.ID+"_masks"))
			pOut := filepath.Join(dir, a.ID+"_preview.jpg")
			previewPaths[a.ID] = pOut
			targets = append(targets, engine.PropagateTarget{
				AssetID:        a.ID,
				WorkPath:       wPath,
				MasksDir:       mDir,
				OutPreviewPath: pOut,
			})
		}

		var perr error
		propRes, perr = s.engine.PropagateAnchor(r.Context(), engine.PropagateAnchorParams{
			AnchorWorkPath: anchorWork,
			AnchorRecipe:   anchorRecipe,
			Targets:        targets,
			AdaptExposure:  adaptEV,
			AdaptWB:        adaptWB,
			RebindRegions:  rebindRegions,
		})
		if perr != nil {
			return perr
		}

		for _, res := range propRes.Results {
			recJSON, _ := json.Marshal(res.Recipe)
			critJSON, _ := json.Marshal(res.Critic)
			committedRev, cerr := s.store.CommitRevision(r.Context(), store.Revision{
				TenantID:   p.TenantID,
				AssetID:    res.AssetID,
				AuthorType: "auto",
				RecipeJSON: string(recJSON),
				CriticJSON: string(critJSON),
				Summary:    fmt.Sprintf("批量锚点传播 (ΔEV %+.2f, ΔCCT %+.0fK)", res.DeltaEV, res.DeltaCCT),
			}, "")
			appliedRevID := ""
			if cerr == nil {
				appliedRevID = committedRev.ID
			}
			previewKey := ""
			if pPath, ok := previewPaths[res.AssetID]; ok {
				if _, serr := os.Stat(pPath); serr == nil {
					key := storage.TenantKey(p.TenantID, "batches", batchID, res.AssetID+"_preview.jpg")
					if _, uerr := s.storage.PutFile(r.Context(), p.TenantID, key, pPath); uerr == nil {
						previewKey = key
					}
				}
			}
			bi := store.BatchItem{
				AssetID:           res.AssetID,
				AnchorRevisionID:  anchorRevID,
				AppliedRevisionID: appliedRevID,
				DeltaEV:           res.DeltaEV,
				DeltaCCT:          res.DeltaCCT,
				DeviationScore:    res.DeviationScore,
				IsOutlier:         res.IsOutlier,
				PreviewKey:        previewKey,
				CriticJSON:        string(critJSON),
				Status:            "propagated",
			}
			_ = s.store.UpdateBatchItemPropagation(r.Context(), p.TenantID, batchID, bi)
			if res.IsOutlier {
				outliers = append(outliers, bi)
			}
		}
		return nil
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	resp := map[string]any{
		"batch_id":                 batchID,
		"anchor_asset_id":          anchorAssetID,
		"anchor_revision_id":       anchorRevID,
		"results":                  propRes.Results,
		"outlier_count":            len(outliers),
		"skipped_geometric_shapes": propRes.SkippedGeometricShapes,
	}
	if req.RunAudit && len(outliers) > 0 {
		contactKey, auditSummary, _ := s.orch.RunBatchAudit(r.Context(), p.TenantID, batchID, outliers)
		resp["contact_sheet_url"] = s.signMediaURL(p.TenantID, contactKey, "contact_sheet")
		resp["audit_summary"] = auditSummary
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleExportBatch(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	batchID := r.PathValue("id")
	var req struct {
		Format  string `json:"format"` // jpeg | png | xmp | cube
		Quality int    `json:"quality"`
		MaxEdge int    `json:"max_edge"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req)
	format := strings.ToLower(strings.TrimSpace(req.Format))
	if format == "" {
		format = "jpeg"
	}
	if req.Quality <= 0 || req.Quality > 100 {
		req.Quality = 95
	}

	batch, items, err := s.store.GetBatch(r.Context(), p.TenantID, batchID)
	if err != nil {
		writeError(w, http.StatusNotFound, "batch not found")
		return
	}

	job, err := s.store.CreateExportJob(r.Context(), store.ExportJob{
		TenantID:       p.TenantID,
		ProjectID:      batch.ProjectID,
		BatchID:        batch.ID,
		Format:         "zip_" + format,
		Status:         "running",
		TotalItems:     len(items),
		DoneItems:      0,
		OutputFilename: fmt.Sprintf("kroma_batch_%s_%s.zip", batch.ID, format),
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Execute async batch ZIP build in background goroutine
	go s.runBatchExportJob(p.TenantID, job, items, format, req.Quality, req.MaxEdge)

	writeJSON(w, http.StatusAccepted, map[string]any{"job": job})
}

func (s *Server) runBatchExportJob(tenantID string, job store.ExportJob, items []store.BatchItem, format string, quality, maxEdge int) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	outKey := storage.TenantKey(tenantID, "exports", job.ID, job.OutputFilename)
	scratchRoot := filepath.Join(s.cfg.DataDir, "scratch")

	err := engine.WithScratchDir(scratchRoot, func(dir string) error {
		zipPath := filepath.Join(dir, job.OutputFilename)
		zf, err := os.Create(zipPath)
		if err != nil {
			return err
		}
		zw := zip.NewWriter(zf)

		done := 0
		for i, it := range items {
			asset, err := s.store.GetAsset(ctx, tenantID, it.AssetID)
			if err != nil {
				continue
			}
			revID := it.AppliedRevisionID
			if revID == "" {
				revID = asset.HeadRevisionID
			}
			rev, err := s.store.GetRevision(ctx, tenantID, revID)
			if err != nil {
				continue
			}
			rec, _ := recipe.Parse([]byte(rev.RecipeJSON))
			baseName := strings.TrimSuffix(asset.Filename, filepath.Ext(asset.Filename))
			ext := "." + format
			if format == "jpeg" {
				ext = ".jpg"
			}
			entryName := fmt.Sprintf("%02d_%s%s", i+1, baseName, ext)
			itemOut := filepath.Join(dir, entryName)
			customLUT := s.stageCustomLUTForRecipe(ctx, tenantID, rec, dir)

			var rerr error
			switch format {
			case "xmp":
				_, rerr = s.engine.ExportXMP(ctx, engine.ExportXMPParams{Recipe: rec, OutPath: itemOut})
			case "cube":
				_, rerr = s.engine.ExportCube(ctx, engine.ExportCubeParams{Recipe: rec, CustomLUTPath: customLUT, Size: 33, Title: baseName, OutPath: itemOut})
			default:
				srcKey := asset.SrcKey
				if srcKey == "" {
					srcKey = asset.WorkKey
				}
				srcLocal := filepath.Join(dir, fmt.Sprintf("src_%d%s", i, filepath.Ext(srcKey)))
				if rerr = s.storage.CopyToPath(ctx, tenantID, srcKey, srcLocal); rerr == nil {
					mDir := s.stageMasksForAsset(ctx, tenantID, asset, filepath.Join(dir, fmt.Sprintf("masks_%d", i)))
					_, rerr = s.engine.RenderExport(ctx, engine.RenderExportParams{
						SrcPath:       srcLocal,
						MasksDir:      mDir,
						Recipe:        rec,
						CustomLUTPath: customLUT,
						OutPath:       itemOut,
						Format:        format,
						Quality:       quality,
						MaxEdge:       maxEdge,
						ColorSpace:    "srgb",
						PreserveExif:  true,
					})
				}
			}
			if rerr != nil {
				continue
			}
			if b, err := os.ReadFile(itemOut); err == nil {
				if fw, err := zw.Create(entryName); err == nil {
					_, _ = fw.Write(b)
				}
			}
			done++
			job.DoneItems = done
			_ = s.store.UpdateExportJob(ctx, job)
		}

		if err := zw.Close(); err != nil {
			_ = zf.Close()
			return err
		}
		if err := zf.Close(); err != nil {
			return err
		}
		n, err := s.storage.PutFile(ctx, tenantID, outKey, zipPath)
		if err != nil {
			return err
		}
		job.OutputKey = outKey
		job.Bytes = n
		return nil
	})

	if err != nil {
		job.Status = "failed"
		job.ErrorMsg = err.Error()
	} else {
		job.Status = "done"
	}
	_ = s.store.UpdateExportJob(ctx, job)
}

func (s *Server) handleGetExportJob(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	job, err := s.store.GetExportJob(r.Context(), p.TenantID, r.PathValue("job_id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "export job not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	resp := map[string]any{"job": job}
	if job.Status == "done" && job.OutputKey != "" {
		resp["download_url"] = s.signMediaURL(p.TenantID, job.OutputKey, "export")
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) stageCustomLUTForRecipe(ctx context.Context, tenantID string, rec recipe.EditRecipe, dir string) string {
	if rec.Look.LookID == nil || !strings.HasPrefix(*rec.Look.LookID, "custom:") {
		return ""
	}
	cid := strings.TrimPrefix(*rec.Look.LookID, "custom:")
	cl, err := s.store.GetCustomLook(ctx, tenantID, cid)
	if err != nil || cl.CubeKey == "" {
		return ""
	}
	dst := filepath.Join(dir, "custom_"+cid+".cube")
	if err := s.storage.CopyToPath(ctx, tenantID, cl.CubeKey, dst); err != nil {
		return ""
	}
	return dst
}

func (s *Server) stageMasksForAsset(ctx context.Context, tenantID string, asset store.Asset, dir string) string {
	var regions []engine.RegionStat
	_ = json.Unmarshal([]byte(asset.RegionsJSON), &regions)
	if len(regions) == 0 {
		return ""
	}
	_ = os.MkdirAll(dir, 0o700)
	for _, rg := range regions {
		if rg.MaskPath != "" {
			_ = s.storage.CopyToPath(ctx, tenantID, rg.MaskPath, filepath.Join(dir, rg.ID+".png"))
		}
	}
	return dir
}
