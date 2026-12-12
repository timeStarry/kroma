package engine

import (
	"context"
	"encoding/json"
	"fmt"

	"kroma/server/internal/recipe"
)

// Engine defines all 16 Rust kroma-engine NDJSON RPC methods from CONTRACTS.md Section 3.
type Engine interface {
	Ping(ctx context.Context) (*PingResult, error)
	PrepareAsset(ctx context.Context, params PrepareAssetParams) (*PrepareAssetResult, error)
	ExtractRegions(ctx context.Context, params ExtractRegionsParams) (*ExtractRegionsResult, error)
	Analyze(ctx context.Context, params AnalyzeParams) (*AnalyzeResult, error)
	SolveBaseline(ctx context.Context, params SolveBaselineParams) (*SolveBaselineResult, error)
	ListLooks(ctx context.Context) (*ListLooksResult, error)
	ExportLookTexture(ctx context.Context, params ExportLookTextureParams) (*ExportLookTextureResult, error)
	ExtractStyleRef(ctx context.Context, params ExtractStyleRefParams) (*ExtractStyleRefResult, error)
	FitReferenceTransfer(ctx context.Context, params FitReferenceTransferParams) (*FitReferenceTransferResult, error)
	RenderSandbox(ctx context.Context, params RenderSandboxParams) (*RenderSandboxResult, error)
	RenderExport(ctx context.Context, params RenderExportParams) (*RenderExportResult, error)
	ExportXMP(ctx context.Context, params ExportXMPParams) (*ExportXMPResult, error)
	ExportCube(ctx context.Context, params ExportCubeParams) (*ExportCubeResult, error)
	ValidateCube(ctx context.Context, params ValidateCubeParams) (*ValidateCubeResult, error)
	ClusterBatch(ctx context.Context, params ClusterBatchParams) (*ClusterBatchResult, error)
	PropagateAnchor(ctx context.Context, params PropagateAnchorParams) (*PropagateAnchorResult, error)
	RenderContactSheet(ctx context.Context, params RenderContactSheetParams) (*RenderContactSheetResult, error)

	HealthCheck(ctx context.Context) error
	Close() error
}

// RPCError represents a structured error returned by kroma-engine.
type RPCError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("engine %s: %s", e.Code, e.Message)
}

type PingResult struct {
	Version    string `json:"version"`
	LooksCount int    `json:"looks_count"`
}

// OpticalExif holds whitelisted non-sensitive optical EXIF tags (<= 16KB; GPS/MakerNote stripped).
// Matches engine/src/io_safe.rs ExifInfo verbatim.
type OpticalExif struct {
	Make             string  `json:"make,omitempty"`
	Model            string  `json:"model,omitempty"`
	Lens             string  `json:"lens,omitempty"`
	ISO              float64 `json:"iso,omitempty"`
	ExposureTime     string  `json:"exposure_time,omitempty"`
	FNumber          string  `json:"f_number,omitempty"`
	FocalLength      string  `json:"focal_length,omitempty"`
	FocalLength35mm  string  `json:"focal_length_35mm,omitempty"`
	DateTimeOriginal string  `json:"date_time_original,omitempty"`
	Orientation      int     `json:"orientation,omitempty"`
	ExposureBias     string  `json:"exposure_bias,omitempty"`
	WhiteBalance     string  `json:"white_balance,omitempty"`
	ColorSpace       string  `json:"color_space,omitempty"`
	Artist           string  `json:"artist,omitempty"`
	Copyright        string  `json:"copyright,omitempty"`
}

type OklabPercentiles struct {
	P05  float64 `json:"p05"`
	P5   float64 `json:"p5"`
	P25  float64 `json:"p25"`
	P50  float64 `json:"p50"`
	P75  float64 `json:"p75"`
	P95  float64 `json:"p95"`
	P995 float64 `json:"p995"`
}

type AutoWBEstimate struct {
	Temp             float64    `json:"temp"`
	Tint             float64    `json:"tint"`
	IlluminantUV     [2]float64 `json:"illuminant_uv"`
	Confidence       float64    `json:"confidence"`
	AmbientProtected bool       `json:"ambient_protected"`
}

type AutoLevelEstimate struct {
	AngleDeg       float64 `json:"angle_deg"`
	Confidence     float64 `json:"confidence"`
	InlierSegments int     `json:"inlier_segments"`
	TotalSegments  int     `json:"total_segments"`
	Applied        bool    `json:"applied"`
	Reason         string  `json:"reason,omitempty"`
}

// Analysis holds global optical diagnostics computed in Linear Rec.709 / OKLab.
// Matches engine/src/analyze.rs OpticalAnalysis verbatim.
type Analysis struct {
	AnalyzedWidth      int               `json:"analyzed_width,omitempty"`
	AnalyzedHeight     int               `json:"analyzed_height,omitempty"`
	OklabPercentiles   OklabPercentiles  `json:"oklab_percentiles"`
	MeanLuma           float64           `json:"mean_luma"`
	CenterLuma         float64           `json:"center_luma,omitempty"`
	MeanChroma         float64           `json:"mean_chroma,omitempty"`
	ShadowClipRatio    float64           `json:"shadow_clip_ratio"`
	HighlightClipRatio float64           `json:"highlight_clip_ratio"`
	MaxRGBP95          float64           `json:"max_rgb_p95,omitempty"`
	MaxRGBP99          float64           `json:"max_rgb_p99,omitempty"`
	MinRGBP05          float64           `json:"min_rgb_p05,omitempty"`
	DarkFraction       float64           `json:"dark_fraction,omitempty"`
	ShadowEntropy      float64           `json:"shadow_entropy,omitempty"`
	SkinRatio          float64           `json:"skin_ratio"`
	IsNightScene       bool              `json:"is_night_scene"`
	SigmaLuma          float64           `json:"sigma_luma,omitempty"`
	SigmaChroma        float64           `json:"sigma_chroma,omitempty"`
	ExifISO            *float64          `json:"exif_iso,omitempty"`
	EffectiveISO       float64           `json:"effective_iso,omitempty"`
	AutoLevel          AutoLevelEstimate `json:"auto_level"`
	AutoWB             AutoWBEstimate    `json:"auto_wb"`
}

// RegionStat describes one semantic region mask and its independent optical metrics.
type RegionStat struct {
	ID         string  `json:"id"`
	AreaPct    float64 `json:"area_pct"`
	Confidence float64 `json:"confidence"`
	MeanLuma   float64 `json:"mean_luma"`
	ClipPct    float64 `json:"clip_pct"`
	HueDeg     float64 `json:"hue_deg"`
	Chroma     float64 `json:"chroma"`
	WBBias     float64 `json:"wb_bias"`
	MaskPath   string  `json:"mask_path,omitempty"`
}

// CriticExemptions are determined strictly by Go Harness (NEVER by LLM arguments).
type CriticExemptions struct {
	HighKey    bool `json:"high_key,omitempty"`
	LowKey     bool `json:"low_key,omitempty"`
	Monochrome bool `json:"monochrome,omitempty"`
	NeonCyber  bool `json:"neon_cyber,omitempty"`
}

// CriticCheck matches engine/src/critic.rs CriticCheck verbatim.
type CriticCheck struct {
	ID          string  `json:"id"`
	Status      string  `json:"status"` // PASS | WARN | FAIL
	Value       float64 `json:"value"`
	BeforeValue float64 `json:"before_value"`
	Delta       float64 `json:"delta"`
	Threshold   string  `json:"threshold"`
	Message     string  `json:"message"`
	Suggestion  string  `json:"suggestion,omitempty"`
}

type CriticReport struct {
	Verdict string        `json:"verdict"` // PASS | WARN | FAIL
	Score   float64       `json:"score"`
	Checks  []CriticCheck `json:"checks"`
}

type LookInfo struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Category     string   `json:"category"`
	MoodTags     []string `json:"mood_tags"`
	Description  string   `json:"description"`
	IsMonochrome bool     `json:"is_monochrome"`
	LUTSize      int      `json:"lut_size"`
}

type DominantHue struct {
	HueDeg float64 `json:"hue_deg"`
	Weight float64 `json:"weight"`
}

// StyleSignature matches engine/src/transfer.rs StyleSignature verbatim.
type StyleSignature struct {
	BlackLift           float64       `json:"black_lift"`
	WhitePoint          float64       `json:"white_point"`
	MidLuma             float64       `json:"mid_luma"`
	ContrastIQR         float64       `json:"contrast_iqr"`
	ShadowCastAB        [2]float64    `json:"shadow_cast_ab"`
	MidtoneCastAB       [2]float64    `json:"midtone_cast_ab"`
	HighlightCastAB     [2]float64    `json:"highlight_cast_ab"`
	MeanChroma          float64       `json:"mean_chroma"`
	ChromaP90           float64       `json:"chroma_p90"`
	DominantNonSkinHues []DominantHue `json:"dominant_non_skin_hues"`
	GrainLevel          float64       `json:"grain_level"`
	IsMonochrome        bool          `json:"is_monochrome"`
	RecommendedLookIDs  []string      `json:"recommended_look_ids"`
}

// --- RPC Params & Results ---

type PrepareAssetParams struct {
	SrcPath        string `json:"src_path"`
	WorkOutPath    string `json:"work_out_path"`
	ThumbOutPath   string `json:"thumb_out_path"`
	AIProxyOutPath string `json:"ai_proxy_out_path"`
}

type PrepareAssetResult struct {
	Width      int         `json:"width"`
	Height     int         `json:"height"`
	WorkWidth  int         `json:"work_width"`
	WorkHeight int         `json:"work_height"`
	ColorSpace string      `json:"color_space"`
	Exif       OpticalExif `json:"exif"`
	Analysis   Analysis    `json:"analysis"`
}

type ExtractRegionsParams struct {
	WorkPath string `json:"work_path"`
	MasksDir string `json:"masks_dir"`
}

type ExtractRegionsResult struct {
	Regions []RegionStat `json:"regions"`
}

type AnalyzeParams struct {
	ImagePath string       `json:"image_path"`
	Exif      *OpticalExif `json:"exif,omitempty"`
}

type AnalyzeResult struct {
	Analysis Analysis `json:"analysis"`
}

type SolveBaselineParams struct {
	ImagePath string       `json:"image_path"`
	Exif      *OpticalExif `json:"exif,omitempty"`
	Style     string       `json:"style"` // natural | vivid | portrait
	Strength  float64      `json:"strength"`
}

type SolveBaselineResult struct {
	Recipe         recipe.EditRecipe `json:"recipe"`
	AppliedActions []string          `json:"applied_actions"`
	Analysis       Analysis          `json:"analysis"`
}

type ListLooksResult struct {
	Looks []LookInfo `json:"looks"`
}

type ExportLookTextureParams struct {
	LookID         string `json:"look_id"`
	CustomCubePath string `json:"custom_cube_path,omitempty"`
	OutBinPath     string `json:"out_bin_path"`
}

type ExportLookTextureResult struct {
	Size      int        `json:"size"`
	Format    string     `json:"format"` // rgba32f_flat
	DomainMin [3]float32 `json:"domain_min,omitempty"`
	DomainMax [3]float32 `json:"domain_max,omitempty"`
}

type ExtractStyleRefParams struct {
	RefImagePath string `json:"ref_image_path"`
}

type ExtractStyleRefResult struct {
	Signature StyleSignature `json:"signature"`
}

type FitReferenceTransferParams struct {
	WorkPath     string  `json:"work_path"`
	MasksDir     string  `json:"masks_dir,omitempty"`
	RefImagePath string  `json:"ref_image_path"`
	Strength     float64 `json:"strength"` // capped <= 65
	ProtectSkin  bool    `json:"protect_skin"`
}

type FitReferenceTransferResult struct {
	Recipe    recipe.EditRecipe `json:"recipe"`
	Signature StyleSignature    `json:"signature"`
	Critic    CriticReport      `json:"critic"`
}

type RenderSandboxParams struct {
	WorkPath      string            `json:"work_path"`
	MasksDir      string            `json:"masks_dir,omitempty"`
	Recipe        recipe.EditRecipe `json:"recipe"`
	CustomLUTPath string            `json:"custom_lut_path,omitempty"`
	OutPath       string            `json:"out_path"`
	CompareMode   string            `json:"compare_mode"` // none | before_after | triptych
	RefPath       string            `json:"ref_path,omitempty"`
	MaxEdge       int               `json:"max_edge"`
	Exemptions    *CriticExemptions `json:"exemptions,omitempty"`
	Exif          *OpticalExif      `json:"exif,omitempty"`
}

type RenderSandboxResult struct {
	Width            int          `json:"width"`
	Height           int          `json:"height"`
	Critic           CriticReport `json:"critic"`
	RegionAfterStats []RegionStat `json:"region_after_stats"`
	RenderMs         int64        `json:"render_ms"`
}

type RenderExportParams struct {
	SrcPath       string            `json:"src_path"`
	MasksDir      string            `json:"masks_dir,omitempty"`
	Recipe        recipe.EditRecipe `json:"recipe"`
	CustomLUTPath string            `json:"custom_lut_path,omitempty"`
	OutPath       string            `json:"out_path"`
	Format        string            `json:"format"` // jpeg | png
	Quality       int               `json:"quality"`
	MaxEdge       int               `json:"max_edge,omitempty"`
	ColorSpace    string            `json:"color_space"` // srgb | display_p3 | adobe_rgb
	PreserveExif  bool              `json:"preserve_exif"`
}

type RenderExportResult struct {
	Width    int   `json:"width"`
	Height   int   `json:"height"`
	Bytes    int64 `json:"bytes"`
	RenderMs int64 `json:"render_ms"`
}

type ExportXMPParams struct {
	Recipe  recipe.EditRecipe `json:"recipe"`
	OutPath string            `json:"out_path"`
}

type ExportXMPResult struct {
	MappedSections []string `json:"mapped_sections"`
	UnmappedNotes  []string `json:"unmapped_notes"`
}

type ExportCubeParams struct {
	Recipe        recipe.EditRecipe `json:"recipe"`
	CustomLUTPath string            `json:"custom_lut_path,omitempty"`
	Size          int               `json:"size"` // 33
	Title         string            `json:"title"`
	OutPath       string            `json:"out_path"`
}

type ExportCubeResult struct {
	Size  int   `json:"size"`
	Bytes int64 `json:"bytes"`
}

type ValidateCubeParams struct {
	CubePath string `json:"cube_path"`
}

type ValidateCubeResult struct {
	Size      int        `json:"size"`
	DomainMin [3]float32 `json:"domain_min"`
	DomainMax [3]float32 `json:"domain_max"`
	Title     string     `json:"title,omitempty"`
}

type ClusterBatchItem struct {
	AssetID   string       `json:"asset_id"`
	ThumbPath string       `json:"thumb_path"`
	Exif      *OpticalExif `json:"exif,omitempty"`
}

type ClusterBatchParams struct {
	Items       []ClusterBatchItem `json:"items"`
	MaxClusters int                `json:"max_clusters,omitempty"`
}

type BatchCluster struct {
	ClusterID     string   `json:"cluster_id"`
	AnchorAssetID string   `json:"anchor_asset_id"`
	AssetIDs      []string `json:"asset_ids"`
	EVStd         float64  `json:"ev_std"`
	CCTStd        float64  `json:"cct_std"`
	Label         string   `json:"label"`
}

type ClusterBatchResult struct {
	Clusters []BatchCluster `json:"clusters"`
}

type PropagateTarget struct {
	AssetID        string `json:"asset_id"`
	WorkPath       string `json:"work_path"`
	MasksDir       string `json:"masks_dir,omitempty"`
	OutPreviewPath string `json:"out_preview_path"`
}

type PropagateAnchorParams struct {
	AnchorWorkPath string            `json:"anchor_work_path"`
	AnchorRecipe   recipe.EditRecipe `json:"anchor_recipe"`
	CustomLUTPath  string            `json:"custom_lut_path,omitempty"`
	Targets        []PropagateTarget `json:"targets"`
	AdaptExposure  bool              `json:"adapt_exposure"`
	AdaptWB        bool              `json:"adapt_wb"`
	RebindRegions  bool              `json:"rebind_regions"`
}

type PropagateItemResult struct {
	AssetID        string            `json:"asset_id"`
	Recipe         recipe.EditRecipe `json:"recipe"`
	Critic         CriticReport      `json:"critic"`
	DeviationScore float64           `json:"deviation_score"`
	DeltaEV        float64           `json:"delta_ev"`
	DeltaCCT       float64           `json:"delta_cct"`
	IsOutlier      bool              `json:"is_outlier"`
}

type PropagateAnchorResult struct {
	Results                []PropagateItemResult `json:"results"`
	SkippedGeometricShapes bool                  `json:"skipped_geometric_shapes"`
}

type ContactSheetItem struct {
	Index     int    `json:"index"`
	Label     string `json:"label"`
	ImagePath string `json:"image_path"`
}

type RenderContactSheetParams struct {
	Items    []ContactSheetItem `json:"items"` // <= 9
	TileSize int                `json:"tile_size"`
	OutPath  string             `json:"out_path"`
}

type RenderContactSheetResult struct {
	Width  int `json:"width"`
	Height int `json:"height"`
	Count  int `json:"count"`
}

// BuiltinLooks returns the 10 curated built-in 17^3 3D LUT Looks defined in CONTRACTS.md Section 4 & engine/src/lut.rs.
func BuiltinLooks() []LookInfo {
	return []LookInfo{
		{
			ID: "fuji_classic_chrome", Name: "富士经典正片", Category: "film",
			MoodTags: []string{"纪实", "低饱和", "青绿", "杂志", "documentary", "muted"},
			Description: "克制低饱和、青绿偏移、微硬暗部、杂志纪实感", IsMonochrome: false, LUTSize: 17,
		},
		{
			ID: "fuji_classic_neg", Name: "富士经典负片", Category: "film",
			MoodTags: []string{"街拍", "高反差", "胶片", "浓郁", "street", "film"},
			Description: "高反差街拍、暗部偏青绿、高光微暖、浓郁红橙", IsMonochrome: false, LUTSize: 17,
		},
		{
			ID: "kodak_portra_400", Name: "柯达 Portra 400", Category: "portrait",
			MoodTags: []string{"人像", "肤色", "温暖", "柔和", "胶片", "portrait"},
			Description: "细腻通透肤色、柔和暖高光、轻抬黑场、胶片人像经典", IsMonochrome: false, LUTSize: 17,
		},
		{
			ID: "kodak_gold_200", Name: "柯达金 200", Category: "film",
			MoodTags: []string{"复古", "暖金", "旅拍", "日落", "warm", "vintage"},
			Description: "暖金日光氛围、复古琥珀中调、轻松旅拍生活感", IsMonochrome: false, LUTSize: 17,
		},
		{
			ID: "japanese_airy", Name: "日系空气清透", Category: "editorial",
			MoodTags: []string{"日系", "清新", "通透", "高调", "空气感", "airy"},
			Description: "高明度低对比、轻微青白高光、通透肤色、轻盈呼吸感", IsMonochrome: false, LUTSize: 17,
		},
		{
			ID: "cinematic_teal_orange", Name: "电影青橙", Category: "cinema",
			MoodTags: []string{"电影感", "青橙", "院线", "夜景", "cinematic", "teal_orange"},
			Description: "暗部青蓝沉稳、高光与肤色暖橘分离、院线层次", IsMonochrome: false, LUTSize: 17,
		},
		{
			ID: "nordic_muted", Name: "北欧极简低饱", Category: "editorial",
			MoodTags: []string{"极简", "北欧", "冷灰", "建筑", "静物", "minimal"},
			Description: "退饱和冷灰中性调、克制青松绿、高级建筑/静物", IsMonochrome: false, LUTSize: 17,
		},
		{
			ID: "editorial_clean", Name: "商业杂志净透", Category: "commercial",
			MoodTags: []string{"商业", "电商", "干净", "通透", "杂志", "clean"},
			Description: "精准白平衡、高微观反差、纯净高光、电商/时尚通用", IsMonochrome: false, LUTSize: 17,
		},
		{
			ID: "moody_emerald", Name: "深邃森系暗调", Category: "moody",
			MoodTags: []string{"森系", "暗调", "情绪", "墨绿", "风光", "moody"},
			Description: "压暗绿叶偏墨绿、低明度厚重阴影、情绪风光/林间", IsMonochrome: false, LUTSize: 17,
		},
		{
			ID: "leica_monochrome", Name: "徕卡高反差黑白", Category: "monochrome",
			MoodTags: []string{"黑白", "银盐", "高反差", "单色", "monochrome", "bw"},
			Description: "银盐质感黑白转换、厚重黑场、高光细腻层次", IsMonochrome: true, LUTSize: 17,
		},
	}
}

// Helper to ensure json.RawMessage import is retained for wire envelope parsing.
var _ = json.RawMessage(nil)
