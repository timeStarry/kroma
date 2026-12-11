package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"kroma/server/internal/engine"
	"kroma/server/internal/recipe"
	"kroma/server/internal/storage"
	"kroma/server/internal/store"
)

// --- Projects & Assets ---

func (s *Server) handleCreateProject(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	var req struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		req.Name = "未命名项目"
	}
	proj, err := s.store.CreateProject(r.Context(), store.Project{
		TenantID:    p.TenantID,
		Name:        strings.TrimSpace(req.Name),
		Description: strings.TrimSpace(req.Description),
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"project": proj})
}

func (s *Server) handleListProjects(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	projects, err := s.store.ListProjects(r.Context(), p.TenantID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"projects": projects})
}

func (s *Server) handleGetProject(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	proj, err := s.store.GetProject(r.Context(), p.TenantID, r.PathValue("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "project not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	assets, _ := s.store.ListAssetsByProject(r.Context(), p.TenantID, proj.ID)
	writeJSON(w, http.StatusOK, map[string]any{
		"project": proj,
		"assets":  s.decorateAssets(p.TenantID, assets),
	})
}

func (s *Server) handleListProjectAssets(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	projectID := r.PathValue("id")
	if _, err := s.store.GetProject(r.Context(), p.TenantID, projectID); err != nil {
		writeError(w, http.StatusNotFound, "project not found")
		return
	}
	assets, err := s.store.ListAssetsByProject(r.Context(), p.TenantID, projectID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"assets": s.decorateAssets(p.TenantID, assets)})
}

func (s *Server) handleUploadAsset(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	projectID := r.PathValue("id")
	if _, err := s.store.GetProject(r.Context(), p.TenantID, projectID); err != nil {
		writeError(w, http.StatusNotFound, "project not found")
		return
	}

	// Defense line #1: strict MaxBytesReader upload cap (50 MB default)
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxUploadBytes)
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "upload exceeds maximum allowed size or invalid multipart")
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "missing multipart field 'file'")
		return
	}
	defer file.Close()

	filename := filepath.Base(header.Filename)
	if filename == "" || filename == "." {
		filename = "upload.jpg"
	}
	data, err := io.ReadAll(file)
	if err != nil {
		writeError(w, http.StatusBadRequest, "failed to read uploaded file")
		return
	}
	if len(data) == 0 {
		writeError(w, http.StatusBadRequest, "empty file upload")
		return
	}

	role := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("role")))
	if role == "" {
		role = strings.ToLower(strings.TrimSpace(r.FormValue("role")))
	}
	if role != "reference" {
		role = "photo"
	}

	asset, rev0, err := s.ingestAssetBytesWithRole(r.Context(), p.TenantID, projectID, filename, role, data)
	if err != nil {
		var rpcErr *engine.RPCError
		if errors.As(err, &rpcErr) && (rpcErr.Code == "E_LIMIT" || rpcErr.Code == "E_DECODE" || rpcErr.Code == "E_INVALID") {
			writeError(w, http.StatusBadRequest, rpcErr.Message)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"asset":    s.decorateAsset(p.TenantID, asset),
		"revision": rev0,
	})
}

func (s *Server) ingestAssetBytes(ctx context.Context, tenantID, projectID, filename string, data []byte) (store.Asset, store.Revision, error) {
	return s.ingestAssetBytesWithRole(ctx, tenantID, projectID, filename, "photo", data)
}

func (s *Server) ingestAssetBytesWithRole(ctx context.Context, tenantID, projectID, filename, assetRole string, data []byte) (store.Asset, store.Revision, error) {
	assetID := "ast_" + uuid.NewString()[:12]
	ext := strings.ToLower(filepath.Ext(filename))
	if ext == "" {
		ext = ".jpg"
	}
	mimeType := http.DetectContentType(data)
	srcKey := storage.TenantKey(tenantID, "assets", assetID, "src"+ext)
	workKey := storage.TenantKey(tenantID, "assets", assetID, "work.jpg")
	thumbKey := storage.TenantKey(tenantID, "assets", assetID, "thumb.jpg")
	proxyKey := storage.TenantKey(tenantID, "assets", assetID, "ai_proxy.jpg")

	scratchRoot := filepath.Join(s.cfg.DataDir, "scratch")
	var prep *engine.PrepareAssetResult
	var regions []engine.RegionStat

	err := engine.WithScratchDir(scratchRoot, func(dir string) error {
		srcPath := filepath.Join(dir, "src"+ext)
		workPath := filepath.Join(dir, "work.jpg")
		thumbPath := filepath.Join(dir, "thumb.jpg")
		proxyPath := filepath.Join(dir, "ai_proxy.jpg")
		masksDir := filepath.Join(dir, "masks")

		if err := os.WriteFile(srcPath, data, 0o600); err != nil {
			return err
		}
		var perr error
		prep, perr = s.engine.PrepareAsset(ctx, engine.PrepareAssetParams{
			SrcPath:        srcPath,
			WorkOutPath:    workPath,
			ThumbOutPath:   thumbPath,
			AIProxyOutPath: proxyPath,
		})
		if perr != nil {
			return perr
		}

		// Persist source & generated derivatives into tenant-scoped ObjectStore
		if _, err := s.storage.PutBytes(ctx, tenantID, srcKey, data); err != nil {
			return err
		}
		if _, err := s.storage.PutFile(ctx, tenantID, workKey, workPath); err != nil {
			return err
		}
		if _, err := s.storage.PutFile(ctx, tenantID, thumbKey, thumbPath); err != nil {
			return err
		}
		if _, err := s.storage.PutFile(ctx, tenantID, proxyKey, proxyPath); err != nil {
			return err
		}

		// Extract semantic region masks (fast CPU <40ms)
		if regRes, rerr := s.engine.ExtractRegions(ctx, engine.ExtractRegionsParams{
			WorkPath: workPath,
			MasksDir: masksDir,
		}); rerr == nil {
			regions = regRes.Regions
			for i := range regions {
				if regions[i].MaskPath != "" {
					mKey := storage.TenantKey(tenantID, "assets", assetID, "masks", regions[i].ID+".png")
					if _, err := s.storage.PutFile(ctx, tenantID, mKey, regions[i].MaskPath); err == nil {
						regions[i].MaskPath = mKey
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return store.Asset{}, store.Revision{}, err
	}

	exifBytes, _ := json.Marshal(prep.Exif)
	analysisBytes, _ := json.Marshal(prep.Analysis)
	regionsBytes, _ := json.Marshal(regions)
	if len(regions) == 0 {
		regionsBytes = []byte("[]")
	}
	defRecipeBytes, _ := json.Marshal(recipe.Default())

	status := "work_ready"
	if len(regions) > 0 {
		status = "regions_ready"
	}

	return s.store.CreateAssetWithInitialRevision(ctx, store.Asset{
		ID:           assetID,
		TenantID:     tenantID,
		ProjectID:    projectID,
		Filename:     filename,
		MimeType:     mimeType,
		Bytes:        int64(len(data)),
		Width:        prep.Width,
		Height:       prep.Height,
		WorkWidth:    prep.WorkWidth,
		WorkHeight:   prep.WorkHeight,
		ColorSpace:   prep.ColorSpace,
		AssetRole:    assetRole,
		Status:       status,
		SrcKey:       srcKey,
		WorkKey:      workKey,
		ThumbKey:     thumbKey,
		AIProxyKey:   proxyKey,
		ExifJSON:     string(exifBytes),
		AnalysisJSON: string(analysisBytes),
		RegionsJSON:  string(regionsBytes),
	}, store.Revision{
		AuthorType: "original",
		RecipeJSON: string(defRecipeBytes),
		CriticJSON: "",
		Summary:    "原片",
	})
}

func (s *Server) handleGetAsset(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	asset, err := s.store.GetAsset(r.Context(), p.TenantID, r.PathValue("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "asset not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	revs, err := s.store.ListLatestRevisions(r.Context(), p.TenantID, asset.ID, 100)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var headRev *store.Revision
	if asset.HeadRevisionID != "" {
		if hr, herr := s.store.GetRevision(r.Context(), p.TenantID, asset.HeadRevisionID); herr == nil && hr.AssetID == asset.ID {
			headRev = &hr
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"asset":         s.decorateAsset(p.TenantID, asset),
		"head_revision": headRev,
		"revisions":     revs,
	})
}

func (s *Server) handleGetRegionMask(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	assetID := r.PathValue("id")
	region := r.PathValue("region")
	if _, err := s.store.GetAsset(r.Context(), p.TenantID, assetID); err != nil {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	key := storage.TenantKey(p.TenantID, "assets", assetID, "masks", region+".png")
	rc, size, err := s.storage.Open(r.Context(), p.TenantID, key)
	if err != nil {
		writeError(w, http.StatusNotFound, "region mask not found")
		return
	}
	defer rc.Close()
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.Header().Set("Cache-Control", "private, max-age=900, immutable")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
}

func (s *Server) decorateAsset(tenantID string, a store.Asset) map[string]any {
	var exif any
	var analysis any
	var regions []engine.RegionStat
	var locked []string
	_ = json.Unmarshal([]byte(a.ExifJSON), &exif)
	_ = json.Unmarshal([]byte(a.AnalysisJSON), &analysis)
	_ = json.Unmarshal([]byte(a.RegionsJSON), &regions)
	_ = json.Unmarshal([]byte(a.LockedFieldsJSON), &locked)
	if locked == nil {
		locked = []string{}
	}

	regionViews := make([]map[string]any, 0, len(regions))
	for _, rg := range regions {
		regionViews = append(regionViews, map[string]any{
			"id":         rg.ID,
			"area_pct":   rg.AreaPct,
			"confidence": rg.Confidence,
			"mean_luma":  rg.MeanLuma,
			"clip_pct":   rg.ClipPct,
			"hue_deg":    rg.HueDeg,
			"chroma":     rg.Chroma,
			"wb_bias":    rg.WBBias,
			"mask_url":   s.signMediaURL(tenantID, rg.MaskPath, "mask"),
		})
	}

	return map[string]any{
		"id":               a.ID,
		"project_id":       a.ProjectID,
		"filename":         a.Filename,
		"mime_type":        a.MimeType,
		"bytes":            a.Bytes,
		"width":            a.Width,
		"height":           a.Height,
		"work_width":       a.WorkWidth,
		"work_height":      a.WorkHeight,
		"color_space":      a.ColorSpace,
		"asset_role":       a.AssetRole,
		"status":           a.Status,
		"head_revision_id": a.HeadRevisionID,
		"locked_fields":    locked,
		"exif":             exif,
		"analysis":         analysis,
		"regions":          regionViews,
		"work_url":         s.signMediaURL(tenantID, a.WorkKey, "work"),
		"thumb_url":        s.signMediaURL(tenantID, a.ThumbKey, "thumb"),
		"ai_proxy_url":     s.signMediaURL(tenantID, a.AIProxyKey, "ai_proxy"),
		"created_at":       a.CreatedAt,
		"updated_at":       a.UpdatedAt,
	}
}

func (s *Server) decorateAssets(tenantID string, assets []store.Asset) []map[string]any {
	out := make([]map[string]any, len(assets))
	for i, a := range assets {
		out[i] = s.decorateAsset(tenantID, a)
	}
	return out
}

// --- Revisions & Field Locks ---

func (s *Server) handleCreateRevision(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	assetID := r.PathValue("id")
	var req struct {
		ExpectedHeadRevisionID string          `json:"expected_head_revision_id"`
		Recipe                 json.RawMessage `json:"recipe"`
		Summary                string          `json:"summary"`
		AuthorType             string          `json:"author_type"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	rec, err := recipe.Parse(req.Recipe)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid EditRecipe v2: "+err.Error())
		return
	}
	asset, err := s.store.GetAsset(r.Context(), p.TenantID, assetID)
	if err != nil {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	var parentRec recipe.EditRecipe
	if prev, err := s.store.GetRevision(r.Context(), p.TenantID, asset.HeadRevisionID); err == nil {
		parentRec, _ = recipe.Parse([]byte(prev.RecipeJSON))
	} else {
		parentRec = recipe.Default()
	}

	diffChips := recipe.ComputeDiffChips(parentRec, rec)
	recJSON, _ := json.Marshal(rec)
	chipsJSON, _ := json.Marshal(diffChips)
	// Always force server-determined author_type to prevent client spoofing of agent/auto/merge provenance.
	const author = "manual"
	summary := strings.TrimSpace(req.Summary)
	if summary == "" {
		summary = "手工参数微调"
	}

	rev, err := s.store.CommitRevision(r.Context(), store.Revision{
		TenantID:         p.TenantID,
		AssetID:          assetID,
		AuthorType:       author,
		RecipeJSON:       string(recJSON),
		LockedFieldsJSON: asset.LockedFieldsJSON,
		CriticJSON:       "", // No Critic evaluated on local manual save (prevents stale/empty {} badge!)
		Summary:          summary,
		DiffChipsJSON:    string(chipsJSON),
	}, req.ExpectedHeadRevisionID)
	if err != nil {
		var conflict store.ErrHeadConflict
		if errors.As(err, &conflict) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":                    conflict.Error(),
				"expected_head_revision_id": conflict.ExpectedHeadID,
				"current_head_revision_id": conflict.CurrentHeadID,
			})
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"revision":   rev,
		"diff_chips": diffChips,
	})
}

func (s *Server) handleSetHead(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	assetID := r.PathValue("id")
	var req struct {
		RevisionID             string `json:"revision_id"`
		CandidateID            string `json:"candidate_id"`
		ExpectedHeadRevisionID string `json:"expected_head_revision_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}

	// Atomically validate (asset ownership, !expired, critic PASS/WARN, expected head) & promote sandbox candidate!
	if req.CandidateID != "" {
		rev, err := s.store.AdoptSandboxCandidate(r.Context(), p.TenantID, assetID, req.CandidateID, req.ExpectedHeadRevisionID)
		if err != nil {
			var conflict store.ErrHeadConflict
			switch {
			case errors.As(err, &conflict):
				writeJSON(w, http.StatusConflict, map[string]any{
					"error":                    conflict.Error(),
					"expected_head_revision_id": conflict.ExpectedHeadID,
					"current_head_revision_id": conflict.CurrentHeadID,
				})
				return
			case errors.Is(err, store.ErrNotFound):
				writeError(w, http.StatusNotFound, "sandbox candidate or asset not found")
				return
			case errors.Is(err, store.ErrCandidateExpired):
				writeError(w, http.StatusGone, "sandbox candidate expired")
				return
			case errors.Is(err, store.ErrCandidateRejected):
				writeError(w, http.StatusUnprocessableEntity, "sandbox candidate failed critic and cannot be adopted")
				return
			default:
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"head_revision_id": rev.ID, "revision": rev})
		return
	}

	if req.RevisionID == "" {
		writeError(w, http.StatusBadRequest, "revision_id or candidate_id is required")
		return
	}
	if err := s.store.SetAssetHead(r.Context(), p.TenantID, assetID, req.RevisionID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "revision not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	rev, _ := s.store.GetRevision(r.Context(), p.TenantID, req.RevisionID)
	writeJSON(w, http.StatusOK, map[string]any{"head_revision_id": req.RevisionID, "revision": rev})
}

func (s *Server) handleUpdateLocks(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	assetID := r.PathValue("id")
	var req struct {
		LockedFields []string `json:"locked_fields"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if err := s.store.UpdateAssetLocks(r.Context(), p.TenantID, assetID, req.LockedFields); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "asset not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"asset_id": assetID, "locked_fields": req.LockedFields})
}

// --- Looks & Taste Profile ---

func (s *Server) handleListLooks(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	builtin := engine.BuiltinLooks()
	if res, err := s.engine.ListLooks(r.Context()); err == nil && len(res.Looks) > 0 {
		builtin = res.Looks
	}
	custom, err := s.store.ListCustomLooks(r.Context(), p.TenantID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"builtin": builtin,
		"custom":  custom,
	})
}

func (s *Server) handleGetLookTexture(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	lookID := r.PathValue("id")
	scratchRoot := filepath.Join(s.cfg.DataDir, "scratch")

	var binData []byte
	var lutSize int
	domainMin := [3]float32{0, 0, 0}
	domainMax := [3]float32{1, 1, 1}
	err := engine.WithScratchDir(scratchRoot, func(dir string) error {
		customPath := ""
		if strings.HasPrefix(lookID, "custom:") {
			cid := strings.TrimPrefix(lookID, "custom:")
			cl, err := s.store.GetCustomLook(r.Context(), p.TenantID, cid)
			if err != nil {
				return err
			}
			if cl.CubeKey == "" {
				return errors.New("custom look is recipe-only and has no 3D LUT texture")
			}
			customPath = filepath.Join(dir, "custom.cube")
			if err := s.storage.CopyToPath(r.Context(), p.TenantID, cl.CubeKey, customPath); err != nil {
				return err
			}
		}
		outBin := filepath.Join(dir, "lut.bin")
		res, err := s.engine.ExportLookTexture(r.Context(), engine.ExportLookTextureParams{
			LookID:         lookID,
			CustomCubePath: customPath,
			OutBinPath:     outBin,
		})
		if err != nil {
			return err
		}
		lutSize = res.Size
		if res.DomainMax[0] > res.DomainMin[0] || res.DomainMax[1] > res.DomainMin[1] || res.DomainMax[2] > res.DomainMin[2] {
			domainMin = res.DomainMin
			domainMax = res.DomainMax
		}
		binData, err = os.ReadFile(outBin)
		return err
	})
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "look not found")
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Kroma-LUT-Size", strconv.Itoa(lutSize))
	w.Header().Set("X-Kroma-LUT-Format", "rgba32f_flat")
	w.Header().Set("X-Kroma-Domain-Min", fmt.Sprintf("%.6g,%.6g,%.6g", domainMin[0], domainMin[1], domainMin[2]))
	w.Header().Set("X-Kroma-Domain-Max", fmt.Sprintf("%.6g,%.6g,%.6g", domainMax[0], domainMax[1], domainMax[2]))
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(binData)
}

func (s *Server) handleCreateCustomLook(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	ct := r.Header.Get("Content-Type")

	// Support multipart upload for .cube LUT files (<= 4 MB, grid size in {17, 33, 65})
	if strings.HasPrefix(ct, "multipart/form-data") {
		r.Body = http.MaxBytesReader(w, r.Body, MaxCubeBytes+64*1024)
		if err := r.ParseMultipartForm(MaxCubeBytes); err != nil {
			writeError(w, http.StatusRequestEntityTooLarge, ".cube LUT exceeds 4MB limit")
			return
		}
		file, header, err := r.FormFile("file")
		if err != nil {
			writeError(w, http.StatusBadRequest, "missing 'file' field for .cube upload")
			return
		}
		defer file.Close()
		cubeBytes, err := io.ReadAll(io.LimitReader(file, MaxCubeBytes+1))
		if err != nil || len(cubeBytes) > MaxCubeBytes {
			writeError(w, http.StatusRequestEntityTooLarge, ".cube LUT exceeds 4MB limit")
			return
		}
		lutSize, err := validateCubeLUT(cubeBytes)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}

		name := strings.TrimSpace(r.FormValue("name"))
		if name == "" {
			name = strings.TrimSuffix(filepath.Base(header.Filename), filepath.Ext(header.Filename))
		}
		isMono := strings.EqualFold(r.FormValue("is_monochrome"), "true")
		lookID := "clook_" + uuid.NewString()[:12]
		cubeKey := storage.TenantKey(p.TenantID, "looks", lookID+".cube")
		if _, err := s.storage.PutBytes(r.Context(), p.TenantID, cubeKey, cubeBytes); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		cl, err := s.store.CreateCustomLook(r.Context(), store.CustomLook{
			ID:           lookID,
			TenantID:     p.TenantID,
			Name:         name,
			Category:     "custom_lut",
			Kind:         "cube",
			Description:  strings.TrimSpace(r.FormValue("description")),
			IsMonochrome: isMono,
			LUTSize:      lutSize,
			CubeKey:      cubeKey,
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"look": cl})
		return
	}

	// JSON Custom Recipe Look
	var req struct {
		Name         string          `json:"name"`
		Category     string          `json:"category"`
		Description  string          `json:"description"`
		MoodTags     []string        `json:"mood_tags"`
		IsMonochrome bool            `json:"is_monochrome"`
		Recipe       json.RawMessage `json:"recipe"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	rec, err := recipe.Parse(req.Recipe)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid recipe: "+err.Error())
		return
	}
	recJSON, _ := json.Marshal(rec)
	tagsJSON, _ := json.Marshal(req.MoodTags)
	if req.Category == "" {
		req.Category = "custom"
	}
	cl, err := s.store.CreateCustomLook(r.Context(), store.CustomLook{
		TenantID:     p.TenantID,
		Name:         strings.TrimSpace(req.Name),
		Category:     req.Category,
		Kind:         "recipe",
		Description:  strings.TrimSpace(req.Description),
		MoodTagsJSON: string(tagsJSON),
		IsMonochrome: req.IsMonochrome,
		RecipeJSON:   string(recJSON),
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"look": cl})
}

func (s *Server) handleDeleteCustomLook(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	lookID := strings.TrimPrefix(strings.TrimSpace(r.PathValue("id")), "custom:")
	deleted, err := s.store.DeleteCustomLook(r.Context(), p.TenantID, lookID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "custom look not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if deleted.CubeKey != "" {
		_ = s.storage.Delete(r.Context(), p.TenantID, deleted.CubeKey)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func validateCubeLUT(data []byte) (int, error) {
	sc := bufio.NewScanner(bytes.NewReader(data))
	lutSize := 0
	tripletCount := 0
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		switch strings.ToUpper(fields[0]) {
		case "LUT_3D_SIZE":
			if len(fields) < 2 {
				return 0, errors.New("malformed LUT_3D_SIZE directive")
			}
			n, err := strconv.Atoi(fields[1])
			if err != nil || (n != 17 && n != 33 && n != 65) {
				return 0, fmt.Errorf("unsupported LUT_3D_SIZE %q: only {17, 33, 65} allowed", fields[1])
			}
			lutSize = n
		case "TITLE", "DOMAIN_MIN", "DOMAIN_MAX", "LUT_1D_SIZE":
			continue
		default:
			if len(fields) == 3 {
				if _, err := strconv.ParseFloat(fields[0], 64); err == nil {
					tripletCount++
				}
			}
		}
	}
	if lutSize == 0 {
		return 0, errors.New("missing LUT_3D_SIZE header in .cube file")
	}
	expected := lutSize * lutSize * lutSize
	if tripletCount != expected {
		return 0, fmt.Errorf(".cube LUT has %d entries, expected %d (%d^3)", tripletCount, expected, lutSize)
	}
	return lutSize, nil
}

func (s *Server) handleGetTaste(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	reqScope := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("scope")))
	projectID := strings.TrimSpace(r.URL.Query().Get("project_id"))

	switch reqScope {
	case "", "tenant", "project":
	default:
		writeError(w, http.StatusBadRequest, "invalid scope; allowed: tenant, project")
		return
	}
	if reqScope == "tenant" {
		projectID = ""
	} else if reqScope == "project" && projectID == "" {
		writeError(w, http.StatusBadRequest, "project_id is required when scope=project")
		return
	}
	if projectID != "" {
		if _, err := s.store.GetProject(r.Context(), p.TenantID, projectID); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, http.StatusNotFound, "project not found")
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}

	tenantTP, err := s.store.GetTasteProfile(r.Context(), p.TenantID, "")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	scope := "tenant"
	activeTP := tenantTP
	var projectTP *store.TasteProfile
	if projectID != "" {
		scope = "project"
		ptp, perr := s.store.GetTasteProfile(r.Context(), p.TenantID, projectID)
		if perr != nil {
			writeError(w, http.StatusInternalServerError, perr.Error())
			return
		}
		projectTP = &ptp
		activeTP = ptp
	}
	mergedContent := strings.TrimSpace(tenantTP.Content)
	if projectTP != nil && strings.TrimSpace(projectTP.Content) != "" {
		if mergedContent != "" {
			mergedContent = mergedContent + "\n" + strings.TrimSpace(projectTP.Content)
		} else {
			mergedContent = strings.TrimSpace(projectTP.Content)
		}
	}
	profileObj := map[string]any{
		"scope":      scope,
		"project_id": projectID,
		"content":    activeTP.Content,
		"merged":     mergedContent,
		"updated_at": activeTP.UpdatedAt,
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"scope":           scope,
		"project_id":      projectID,
		"content":         activeTP.Content,
		"profile":         profileObj,
		"taste_profile":   profileObj,
		"tenant_profile":  tenantTP,
		"project_profile": projectTP,
	})
}

func (s *Server) handlePutTaste(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	var req struct {
		Scope     string `json:"scope"`
		ProjectID string `json:"project_id"`
		Content   string `json:"content"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	reqScope := strings.ToLower(strings.TrimSpace(req.Scope))
	switch reqScope {
	case "", "tenant", "project":
	default:
		writeError(w, http.StatusBadRequest, "invalid scope; allowed: tenant, project")
		return
	}
	projectID := strings.TrimSpace(req.ProjectID)
	if reqScope == "tenant" {
		projectID = ""
	} else if reqScope == "project" && projectID == "" {
		writeError(w, http.StatusBadRequest, "project_id is required when scope=project")
		return
	}
	if projectID != "" {
		if _, err := s.store.GetProject(r.Context(), p.TenantID, projectID); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, http.StatusNotFound, "project not found")
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	tp, err := s.store.UpsertTasteProfile(r.Context(), p.TenantID, projectID, strings.TrimSpace(req.Content))
	if err != nil {
		if errors.Is(err, store.ErrTasteProfileTooLong) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	scope := "tenant"
	if projectID != "" {
		scope = "project"
	}
	profileObj := map[string]any{
		"scope":      scope,
		"project_id": projectID,
		"content":    tp.Content,
		"updated_at": tp.UpdatedAt,
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"scope":         scope,
		"project_id":    projectID,
		"content":       tp.Content,
		"profile":       profileObj,
		"taste_profile": profileObj,
	})
}
