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
	"unicode"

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
		RevisionID   string          `json:"revision_id"`
		Format       string          `json:"format"` // jpeg | png | xmp | cube | json
		Quality      int             `json:"quality"`
		MaxEdge      int             `json:"max_edge"`
		ColorSpace   string          `json:"color_space"` // srgb | display_p3 | adobe_rgb
		PreserveExif *bool           `json:"preserve_exif"`
		Recipe       json.RawMessage `json:"recipe,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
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

	var rec recipe.EditRecipe
	if len(strings.TrimSpace(string(req.Recipe))) > 2 {
		rec, err = recipe.Parse(req.Recipe)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid recipe payload: "+err.Error())
			return
		}
	} else {
		rec, err = recipe.Parse([]byte(rev.RecipeJSON))
		if err != nil {
			writeError(w, http.StatusInternalServerError, "corrupt recipe json")
			return
		}
	}

	jobID := "exp_" + uuid.NewString()[:12]
	baseName := sanitizeFilenameBase(asset.Filename)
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
			srcKey := asset.SrcKey
			if srcKey == "" {
				srcKey = asset.WorkKey
			}
			srcExt := filepath.Ext(srcKey)
			if srcExt == "" {
				srcExt = ".jpg"
			}
			srcLocal := filepath.Join(dir, "src"+srcExt)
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

	// ListAssetsByProject already excludes asset_role='reference'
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

	writeJSON(w, http.StatusCreated, s.buildBatchResponse(r.Context(), p.TenantID, batch, savedItems, false))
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
	writeJSON(w, http.StatusOK, s.buildBatchResponse(r.Context(), p.TenantID, batch, items, false))
}

// handlePatchBatchClusters supports BOTH full-cluster list updates ({"clusters":[...]})
// AND single-cluster anchor/membership updates ({"cluster_id":"...","anchor_asset_id":"..."}),
// never overwriting clusters_json with "null".
func (s *Server) handlePatchBatchClusters(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	batchID := r.PathValue("id")
	var req struct {
		Clusters      []engine.BatchCluster `json:"clusters"`
		ClusterID     string                `json:"cluster_id"`
		AnchorAssetID string                `json:"anchor_asset_id"`
		AssetIDs      []string              `json:"asset_ids"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}

	batch, existingItems, err := s.store.GetBatch(r.Context(), p.TenantID, batchID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "batch not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var clusters []engine.BatchCluster
	if len(req.Clusters) > 0 {
		clusters = req.Clusters
	} else if req.ClusterID != "" {
		_ = json.Unmarshal([]byte(batch.ClustersJSON), &clusters)
		found := false
		for i := range clusters {
			if clusters[i].ClusterID == req.ClusterID {
				if req.AnchorAssetID != "" {
					clusters[i].AnchorAssetID = req.AnchorAssetID
				}
				if len(req.AssetIDs) > 0 {
					clusters[i].AssetIDs = req.AssetIDs
				}
				found = true
				break
			}
		}
		if !found {
			writeError(w, http.StatusNotFound, "cluster_id not found in batch")
			return
		}
	} else {
		writeError(w, http.StatusBadRequest, "clusters array or cluster_id is required")
		return
	}

	if clusters == nil {
		clusters = []engine.BatchCluster{}
	}
	clustersJSON, _ := json.Marshal(clusters)
	var updates []store.BatchItem
	for _, cl := range clusters {
		for _, aid := range cl.AssetIDs {
			updates = append(updates, store.BatchItem{
				AssetID:   aid,
				ClusterID: cl.ClusterID,
				IsAnchor:  aid == cl.AnchorAssetID,
			})
		}
	}
	if err := s.store.UpdateBatchClusters(r.Context(), p.TenantID, batchID, string(clustersJSON), updates); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = existingItems
	updatedBatch, updatedItems, err := s.store.GetBatch(r.Context(), p.TenantID, batchID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	resp := s.buildBatchResponse(r.Context(), p.TenantID, updatedBatch, updatedItems, false)
	resp["ok"] = true
	writeJSON(w, http.StatusOK, resp)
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
		customLUTPath := s.stageCustomLUTForRecipe(r.Context(), p.TenantID, anchorRecipe, dir)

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
			CustomLUTPath:  customLUTPath,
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

	updatedBatch, updatedItems, _ := s.store.GetBatch(r.Context(), p.TenantID, batchID)
	resp := s.buildBatchResponse(r.Context(), p.TenantID, updatedBatch, updatedItems, propRes.SkippedGeometricShapes)
	resp["anchor_asset_id"] = anchorAssetID
	resp["anchor_revision_id"] = anchorRevID
	resp["results"] = propRes.Results
	resp["outlier_count"] = len(outliers)

	if req.RunAudit && len(outliers) > 0 {
		auditRes, _ := s.orch.RunBatchAudit(r.Context(), p.TenantID, batchID, outliers)
		if auditRes != nil {
			resp["contact_sheet_url"] = s.signMediaURL(p.TenantID, auditRes.ContactSheetKey, "contact_sheet")
			resp["audit_summary"] = auditRes.Summary
			resp["audit_repairs"] = auditRes.Repairs
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleAuditBatch runs Tier-2 3x3 outlier contact-sheet VLM audit and auto-repairs outlier frames.
func (s *Server) handleAuditBatch(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	batchID := r.PathValue("id")
	var req struct {
		ClusterID string   `json:"cluster_id"`
		AssetIDs  []string `json:"asset_ids"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req)

	_, items, err := s.store.GetBatch(r.Context(), p.TenantID, batchID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "batch not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	allow := make(map[string]bool, len(req.AssetIDs))
	for _, id := range req.AssetIDs {
		allow[id] = true
	}
	var targets []store.BatchItem
	for _, it := range items {
		if req.ClusterID != "" && it.ClusterID != req.ClusterID {
			continue
		}
		if len(allow) > 0 {
			if allow[it.AssetID] {
				targets = append(targets, it)
			}
			continue
		}
		if it.IsOutlier {
			targets = append(targets, it)
		}
	}
	// If no item was flagged as outlier yet, audit top items (up to 9) when explicitly requested
	if len(targets) == 0 && len(items) > 0 && len(allow) == 0 {
		limit := min(9, len(items))
		targets = items[:limit]
	}

	auditRes, err := s.orch.RunBatchAudit(r.Context(), p.TenantID, batchID, targets)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	updatedBatch, updatedItems, _ := s.store.GetBatch(r.Context(), p.TenantID, batchID)
	resp := s.buildBatchResponse(r.Context(), p.TenantID, updatedBatch, updatedItems, false)
	resp["contact_sheet_url"] = s.signMediaURL(p.TenantID, auditRes.ContactSheetKey, "contact_sheet")
	resp["summary"] = auditRes.Summary
	resp["repairs"] = auditRes.Repairs
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleExportBatch(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	batchID := r.PathValue("id")
	var req struct {
		Format      string `json:"format"` // strict whitelist: jpeg | png | xmp | cube
		Quality     int    `json:"quality"`
		MaxEdge     int    `json:"max_edge"`
		OnlyInliers bool   `json:"only_inliers"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	format := strings.ToLower(strings.TrimSpace(req.Format))
	if format == "" {
		format = "jpeg"
	}
	// P0-1 Security Fix: strict format whitelist!
	switch format {
	case "jpeg", "png", "xmp", "cube":
	default:
		writeError(w, http.StatusBadRequest, "unsupported batch export format; allowed: jpeg, png, xmp, cube")
		return
	}
	if req.Quality <= 0 || req.Quality > 100 {
		req.Quality = 95
	}

	batch, items, err := s.store.GetBatch(r.Context(), p.TenantID, batchID)
	if err != nil {
		writeError(w, http.StatusNotFound, "batch not found")
		return
	}

	filtered := make([]store.BatchItem, 0, len(items))
	for _, it := range items {
		if req.OnlyInliers && it.IsOutlier {
			continue
		}
		filtered = append(filtered, it)
	}
	if len(filtered) == 0 {
		writeError(w, http.StatusBadRequest, "no batch items eligible for export")
		return
	}

	job, err := s.store.CreateExportJob(r.Context(), store.ExportJob{
		TenantID:       p.TenantID,
		ProjectID:      batch.ProjectID,
		BatchID:        batch.ID,
		Format:         "zip_" + format,
		Status:         "running",
		TotalItems:     len(filtered),
		DoneItems:      0,
		OutputFilename: fmt.Sprintf("kroma_batch_%s_%s.zip", sanitizeFilenameBase(batch.ID), format),
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Track with WaitGroup for graceful shutdown & bound concurrency via exportSem
	s.exportWG.Add(1)
	go func() {
		defer s.exportWG.Done()
		s.exportSem <- struct{}{}
		defer func() { <-s.exportSem }()
		s.runBatchExportJob(p.TenantID, job, filtered, format, req.Quality, req.MaxEdge)
	}()

	writeJSON(w, http.StatusAccepted, map[string]any{
		"job_id": job.ID,
		"status": job.Status,
		"job":    job,
	})
}

func (s *Server) runBatchExportJob(tenantID string, job store.ExportJob, items []store.BatchItem, format string, quality, maxEdge int) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	outKey := storage.TenantKey(tenantID, "exports", job.ID, job.OutputFilename)
	scratchRoot := filepath.Join(s.cfg.DataDir, "scratch")

	var failedItems []string
	done := 0

	err := engine.WithScratchDir(scratchRoot, func(dir string) error {
		zipPath := filepath.Join(dir, job.OutputFilename)
		zf, err := os.Create(zipPath)
		if err != nil {
			return err
		}
		zw := zip.NewWriter(zf)

		for i, it := range items {
			asset, err := s.store.GetAsset(ctx, tenantID, it.AssetID)
			if err != nil {
				failedItems = append(failedItems, it.AssetID+": asset not found")
				continue
			}
			revID := it.AppliedRevisionID
			if revID == "" {
				revID = asset.HeadRevisionID
			}
			rev, err := s.store.GetRevision(ctx, tenantID, revID)
			if err != nil {
				failedItems = append(failedItems, it.AssetID+": revision not found")
				continue
			}
			rec, _ := recipe.Parse([]byte(rev.RecipeJSON))
			baseName := sanitizeFilenameBase(asset.Filename)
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
				srcExt := filepath.Ext(srcKey)
				if srcExt == "" {
					srcExt = ".jpg"
				}
				srcLocal := filepath.Join(dir, fmt.Sprintf("src_%d%s", i, srcExt))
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
				failedItems = append(failedItems, it.AssetID+": "+rerr.Error())
				continue
			}

			// Stream file into ZIP via os.Open + io.Copy (avoid full-file os.ReadFile RAM spikes)
			inFile, oerr := os.Open(itemOut)
			if oerr != nil {
				failedItems = append(failedItems, it.AssetID+": "+oerr.Error())
				continue
			}
			fw, werr := zw.Create(entryName)
			if werr != nil {
				_ = inFile.Close()
				failedItems = append(failedItems, it.AssetID+": "+werr.Error())
				continue
			}
			_, cerr := io.Copy(fw, inFile)
			_ = inFile.Close()
			if cerr != nil {
				failedItems = append(failedItems, it.AssetID+": "+cerr.Error())
				continue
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
		// P0-1 Fix: NEVER silently mark an empty or partially failed ZIP as "done"!
		if len(failedItems) > 0 || (done == 0 && len(items) > 0) {
			return fmt.Errorf("batch export failed (%d/%d succeeded): %s", done, len(items), strings.Join(failedItems, "; "))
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
	progress := 0.0
	if job.TotalItems > 0 {
		progress = float64(job.DoneItems) / float64(job.TotalItems)
	} else if job.Status == "done" {
		progress = 1.0
	}
	resp := map[string]any{
		"job_id":     job.ID,
		"status":     job.Status,
		"progress":   progress,
		"done_items": job.DoneItems,
		"total_items": job.TotalItems,
		"error_msg":  job.ErrorMsg,
		"job":        job,
	}
	if job.Status == "done" && job.OutputKey != "" {
		resp["download_url"] = s.signMediaURL(p.TenantID, job.OutputKey, "export")
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) buildBatchResponse(ctx context.Context, tenantID string, batch store.Batch, items []store.BatchItem, skippedGeo bool) map[string]any {
	var clusters []engine.BatchCluster
	_ = json.Unmarshal([]byte(batch.ClustersJSON), &clusters)

	byCluster := make(map[string][]map[string]any)
	itemViews := make([]map[string]any, 0, len(items))

	for _, it := range items {
		var crit any
		if it.CriticJSON != "" && it.CriticJSON != "{}" {
			_ = json.Unmarshal([]byte(it.CriticJSON), &crit)
		}
		filename := it.AssetID
		thumbURL := s.signMediaURL(tenantID, it.PreviewKey, "batch_preview")
		var recObj any
		if a, err := s.store.GetAsset(ctx, tenantID, it.AssetID); err == nil {
			filename = a.Filename
			if thumbURL == "" {
				thumbURL = s.signMediaURL(tenantID, a.ThumbKey, "thumb")
			}
			revID := it.AppliedRevisionID
			if revID == "" {
				revID = a.HeadRevisionID
			}
			if rev, rerr := s.store.GetRevision(ctx, tenantID, revID); rerr == nil {
				if parsed, perr := recipe.Parse([]byte(rev.RecipeJSON)); perr == nil {
					recObj = parsed
				}
			}
		}
		card := map[string]any{
			"id":                  it.ID,
			"asset_id":            it.AssetID,
			"filename":            filename,
			"thumb_url":           thumbURL,
			"preview_url":         thumbURL,
			"cluster_id":          it.ClusterID,
			"is_anchor":           it.IsAnchor,
			"anchor_revision_id":  it.AnchorRevisionID,
			"applied_revision_id": it.AppliedRevisionID,
			"delta_ev":            it.DeltaEV,
			"delta_cct":           it.DeltaCCT,
			"deviation_score":     it.DeviationScore,
			"is_outlier":          it.IsOutlier,
			"critic":              crit,
			"recipe":              recObj,
			"status":              it.Status,
		}
		itemViews = append(itemViews, card)
		byCluster[it.ClusterID] = append(byCluster[it.ClusterID], card)
	}

	clusterViews := make([]map[string]any, 0, len(clusters))
	for _, cl := range clusters {
		cards := byCluster[cl.ClusterID]
		if cards == nil {
			cards = []map[string]any{}
		}
		clusterViews = append(clusterViews, map[string]any{
			"cluster_id":      cl.ClusterID,
			"label":           cl.Label,
			"anchor_asset_id": cl.AnchorAssetID,
			"asset_ids":       cl.AssetIDs,
			"ev_std":          cl.EVStd,
			"cct_std":         cl.CCTStd,
			"items":           cards,
		})
	}

	return map[string]any{
		"batch_id":                 batch.ID,
		"project_id":               batch.ProjectID,
		"batch":                    batch,
		"clusters":                 clusterViews,
		"items":                    itemViews,
		"skipped_geometric_shapes": skippedGeo,
	}
}

// sanitizeFilenameBase removes directory separators, ".." traversal sequences, and control characters
// to prevent ZIP Slip or local path traversal when writing exported entries.
func sanitizeFilenameBase(filename string) string {
	// Strip both POSIX and Windows directory prefixes
	s := strings.ReplaceAll(filename, "\\", "/")
	if idx := strings.LastIndexByte(s, '/'); idx >= 0 {
		s = s[idx+1:]
	}
	ext := filepath.Ext(s)
	if ext != "" && len(ext) < len(s) {
		s = strings.TrimSuffix(s, ext)
	}
	s = strings.ReplaceAll(s, "..", "_")
	var sb strings.Builder
	for _, r := range s {
		if r == '/' || r == '\\' || r == ':' || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|' || unicode.IsControl(r) {
			sb.WriteByte('_')
			continue
		}
		sb.WriteRune(r)
	}
	out := strings.Trim(sb.String(), ". ")
	if out == "" {
		return "photo"
	}
	if len([]rune(out)) > 80 {
		out = string([]rune(out)[:80])
	}
	return out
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
