package httpapi

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// handleImportSamples imports 3 curated built-in sample photos into the project for instant
// zero-friction onboarding. If SAMPLES_DIR contains image files, up to 3 are loaded from disk;
// otherwise 3 rich synthetic photographic scenes (portrait, street neon, misty landscape) are generated.
func (s *Server) handleImportSamples(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	projectID := r.PathValue("id")
	if _, err := s.store.GetProject(r.Context(), p.TenantID, projectID); err != nil {
		writeError(w, http.StatusNotFound, "project not found")
		return
	}

	type sampleFile struct {
		name string
		data []byte
	}
	var samples []sampleFile

	if s.cfg.SamplesDir != "" {
		if entries, err := os.ReadDir(s.cfg.SamplesDir); err == nil {
			for _, ent := range entries {
				if ent.IsDir() {
					continue
				}
				ext := strings.ToLower(filepath.Ext(ent.Name()))
				if ext != ".jpg" && ext != ".jpeg" && ext != ".png" && ext != ".webp" {
					continue
				}
				if b, err := os.ReadFile(filepath.Join(s.cfg.SamplesDir, ent.Name())); err == nil && len(b) > 0 {
					samples = append(samples, sampleFile{name: ent.Name(), data: b})
					if len(samples) >= 3 {
						break
					}
				}
			}
		}
	}

	if len(samples) == 0 {
		samples = []sampleFile{
			{name: "sample_portrait_golden.jpg", data: generateSampleScene("portrait")},
			{name: "sample_street_neon.jpg", data: generateSampleScene("street")},
			{name: "sample_landscape_mist.jpg", data: generateSampleScene("landscape")},
		}
	}

	imported := make([]map[string]any, 0, len(samples))
	for _, sf := range samples {
		asset, _, err := s.ingestAssetBytes(r.Context(), p.TenantID, projectID, sf.name, sf.data)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "import sample "+sf.name+": "+err.Error())
			return
		}
		imported = append(imported, s.decorateAsset(p.TenantID, asset))
	}
	writeJSON(w, http.StatusCreated, map[string]any{"assets": imported})
}

func generateSampleScene(scene string) []byte {
	const w, h = 960, 640
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		fy := float64(y) / float64(h)
		for x := 0; x < w; x++ {
			fx := float64(x) / float64(w)
			var r, g, b float64
			switch scene {
			case "portrait":
				// Warm golden sky + soft bokeh foliage + central skin-tone subject
				dx, dy := (fx-0.5)*1.8, (fy-0.52)*1.4
				dist := math.Hypot(dx, dy)
				if dist < 0.34 {
					// Skin midtone with subtle directional key light
					shade := 0.85 + 0.15*(0.5-fx)
					r, g, b = 0.80*shade, 0.62*shade, 0.50*shade
				} else if fy < 0.42 {
					r, g, b = 0.78+0.16*fx, 0.72+0.12*(1-fy), 0.68+0.18*(1-fx)
				} else {
					r, g, b = 0.24+0.12*fx, 0.38+0.14*(1-fy), 0.22+0.08*fx
				}
			case "street":
				// Deep dusk blue street + warm amber streetlights + cyan neon sign
				r, g, b = 0.08+0.06*(1-fy), 0.10+0.08*(1-fy), 0.18+0.14*(1-fy)
				dAmber := math.Hypot(fx-0.28, fy-0.35)
				dCyan := math.Hypot(fx-0.72, fy-0.42)
				glowA := math.Exp(-dAmber * dAmber * 22)
				glowC := math.Exp(-dCyan * dCyan * 25)
				r += 0.85*glowA + 0.10*glowC
				g += 0.52*glowA + 0.68*glowC
				b += 0.18*glowA + 0.82*glowC
			default: // landscape
				// Bright overcast mountain sky + emerald ridge + misty valley
				ridge := 0.48 + 0.08*math.Sin(fx*math.Pi*2.3) + 0.03*math.Cos(fx*math.Pi*6)
				if fy < ridge {
					r, g, b = 0.58+0.25*fy, 0.68+0.20*fy, 0.84+0.10*fy
				} else {
					depth := (fy - ridge) / (1 - ridge)
					mist := math.Exp(-depth * 3.5) * 0.28
					r = 0.16 + 0.10*depth + mist
					g = 0.32 + 0.16*(1-depth) + mist
					b = 0.22 + 0.08*depth + mist*1.1
				}
			}
			img.SetRGBA(x, y, color.RGBA{
				R: uint8(clampUnit(r) * 255),
				G: uint8(clampUnit(g) * 255),
				B: uint8(clampUnit(b) * 255),
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	_ = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 92})
	return buf.Bytes()
}

func clampUnit(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
