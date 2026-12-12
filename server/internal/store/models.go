package store

import (
	"errors"
	"fmt"
	"time"
)

var (
	ErrNotFound             = errors.New("record not found")
	ErrQuotaExceeded        = errors.New("monthly quota exceeded")
	ErrTasteProfileTooLong  = errors.New("taste profile exceeds 600 runes / 2048 bytes limit")
	ErrCandidateExpired     = errors.New("sandbox candidate expired")
	ErrCandidateRejected    = errors.New("sandbox candidate rejected by critic")
	ErrInvalidBatchClusters = errors.New("invalid batch cluster membership")
	ErrLockChanged          = errors.New("asset locked_fields changed concurrently")
)

// ErrHeadConflict is returned when an optimistic revision commit encounters a newer head.
type ErrHeadConflict struct {
	ExpectedHeadID string
	CurrentHeadID  string
}

func (e ErrHeadConflict) Error() string {
	return fmt.Sprintf("head revision conflict: expected %s, current %s", e.ExpectedHeadID, e.CurrentHeadID)
}

type Tenant struct {
	ID                 string    `json:"id"`
	Name               string    `json:"name"`
	Plan               string    `json:"plan"`
	MonthlyQuotaUnits  int64     `json:"monthly_quota_units"`
	UsedQuotaUnits     int64     `json:"used_quota_units"`
	ReservedQuotaUnits int64     `json:"reserved_quota_units"`
	QuotaResetAt       time.Time `json:"quota_reset_at"`
	CreatedAt          time.Time `json:"created_at"`
}

type User struct {
	ID           string    `json:"id"`
	TenantID     string    `json:"tenant_id"`
	Email        string    `json:"email"`
	DisplayName  string    `json:"display_name"`
	Role         string    `json:"role"`
	PasswordHash string    `json:"-"`
	CreatedAt    time.Time `json:"created_at"`
}

type Session struct {
	ID        string    `json:"id"`
	TenantID  string    `json:"tenant_id"`
	UserID    string    `json:"user_id"`
	TokenHash string    `json:"-"`
	ExpiresAt time.Time `json:"expires_at"`
	CreatedAt time.Time `json:"created_at"`
}

type APIKey struct {
	ID         string     `json:"id"`
	TenantID   string     `json:"tenant_id"`
	UserID     string     `json:"user_id"`
	Name       string     `json:"name"`
	KeyPrefix  string     `json:"key_prefix"`
	KeyHash    string     `json:"-"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
}

type QuotaReservation struct {
	ID            string     `json:"id"`
	TenantID      string     `json:"tenant_id"`
	RunID         string     `json:"run_id"`
	ReservedUnits int64      `json:"reserved_units"`
	ActualUnits   int64      `json:"actual_units"`
	Status        string     `json:"status"` // reserved | settled | released
	CreatedAt     time.Time  `json:"created_at"`
	SettledAt     *time.Time `json:"settled_at,omitempty"`
}

type Project struct {
	ID          string    `json:"id"`
	TenantID    string    `json:"tenant_id"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type Asset struct {
	ID               string    `json:"id"`
	TenantID         string    `json:"tenant_id"`
	ProjectID        string    `json:"project_id"`
	Filename         string    `json:"filename"`
	MimeType         string    `json:"mime_type"`
	Bytes            int64     `json:"bytes"`
	Width            int       `json:"width"`
	Height           int       `json:"height"`
	WorkWidth        int       `json:"work_width"`
	WorkHeight       int       `json:"work_height"`
	ColorSpace       string    `json:"color_space"`
	AssetRole        string    `json:"asset_role"` // photo | reference
	Status           string    `json:"status"`     // uploaded | thumb_ready | work_ready | regions_ready
	SrcKey           string    `json:"src_key"`
	WorkKey          string    `json:"work_key"`
	ThumbKey         string    `json:"thumb_key"`
	AIProxyKey       string    `json:"ai_proxy_key"`
	ExifJSON         string    `json:"exif_json"`
	AnalysisJSON     string    `json:"analysis_json"`
	RegionsJSON      string    `json:"regions_json"`
	HeadRevisionID   string    `json:"head_revision_id"`
	LockedFieldsJSON string    `json:"locked_fields_json"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

type Revision struct {
	ID               string    `json:"id"`
	TenantID         string    `json:"tenant_id"`
	AssetID          string    `json:"asset_id"`
	ParentRevisionID string    `json:"parent_revision_id"`
	AuthorType       string    `json:"author_type"` // original | auto | agent | user | variant | merge
	RecipeJSON       string    `json:"recipe_json"`
	LayerMetaJSON    string    `json:"layer_meta_json"`
	LockedFieldsJSON string    `json:"locked_fields_json"`
	CriticJSON       string    `json:"critic_json"`
	Summary          string    `json:"summary"`
	IntentTagsJSON   string    `json:"intent_tags_json"`
	DiffChipsJSON    string    `json:"diff_chips_json"`
	IsBranchConflict bool      `json:"is_branch_conflict"`
	CreatedAt        time.Time `json:"created_at"`
}

type CustomLook struct {
	ID           string    `json:"id"`
	TenantID     string    `json:"tenant_id"`
	Name         string    `json:"name"`
	Category     string    `json:"category"`
	Kind         string    `json:"kind"` // recipe | cube
	Description  string    `json:"description"`
	MoodTagsJSON string    `json:"mood_tags_json"`
	IsMonochrome bool      `json:"is_monochrome"`
	LUTSize      int       `json:"lut_size"`
	RecipeJSON   string    `json:"recipe_json"`
	CubeKey      string    `json:"cube_key"`
	CreatedAt    time.Time `json:"created_at"`
}

type Batch struct {
	ID           string    `json:"id"`
	TenantID     string    `json:"tenant_id"`
	ProjectID    string    `json:"project_id"`
	Name         string    `json:"name"`
	Status       string    `json:"status"`
	ClustersJSON string    `json:"clusters_json"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

type BatchItem struct {
	ID                string    `json:"id"`
	TenantID          string    `json:"tenant_id"`
	BatchID           string    `json:"batch_id"`
	AssetID           string    `json:"asset_id"`
	ClusterID         string    `json:"cluster_id"`
	IsAnchor          bool      `json:"is_anchor"`
	AnchorRevisionID  string    `json:"anchor_revision_id"`
	AppliedRevisionID string    `json:"applied_revision_id"`
	DeltaEV           float64   `json:"delta_ev"`
	DeltaCCT          float64   `json:"delta_cct"`
	DeviationScore    float64   `json:"deviation_score"`
	IsOutlier         bool      `json:"is_outlier"`
	PreviewKey        string    `json:"preview_key"`
	CriticJSON        string    `json:"critic_json"`
	Status            string    `json:"status"`
	UpdatedAt         time.Time `json:"updated_at"`
}

type ExportJob struct {
	ID             string    `json:"id"`
	TenantID       string    `json:"tenant_id"`
	ProjectID      string    `json:"project_id"`
	BatchID        string    `json:"batch_id"`
	AssetID        string    `json:"asset_id"`
	Format         string    `json:"format"`
	Status         string    `json:"status"` // pending | running | done | failed
	TotalItems     int       `json:"total_items"`
	DoneItems      int       `json:"done_items"`
	OutputKey      string    `json:"output_key"`
	OutputFilename string    `json:"output_filename"`
	Bytes          int64     `json:"bytes"`
	MetaJSON       string    `json:"meta_json"`
	ErrorMsg       string    `json:"error_msg"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

type AgentRun struct {
	ID               string    `json:"id"`
	TenantID         string    `json:"tenant_id"`
	AssetID          string    `json:"asset_id"`
	BatchID          string    `json:"batch_id"`
	BaseRevisionID   string    `json:"base_revision_id"`
	Mode             string    `json:"mode"`
	Route            string    `json:"route"`
	Prompt           string    `json:"prompt"`
	RefAssetID       string    `json:"ref_asset_id"`
	Status           string    `json:"status"` // queued|running|awaiting_selection|committed|conflict|safe_abort|cancelled|failed
	ResultRevisionID string    `json:"result_revision_id"`
	UsageJSON        string    `json:"usage_json"`
	ErrorMsg         string    `json:"error_msg"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

type AgentEvent struct {
	ID          int64     `json:"id"`
	TenantID    string    `json:"tenant_id"`
	RunID       string    `json:"run_id"`
	EventType   string    `json:"event_type"`
	PayloadJSON string    `json:"payload_json"`
	CreatedAt   time.Time `json:"created_at"`
}

type SandboxCandidate struct {
	ID                      string    `json:"id"`
	TenantID                string    `json:"tenant_id"`
	RunID                   string    `json:"run_id"`
	AssetID                 string    `json:"asset_id"`
	Label                   string    `json:"label"`
	StyleHint               string    `json:"style_hint"`
	RecipeJSON              string    `json:"recipe_json"`
	CriticJSON              string    `json:"critic_json"`
	RegionStatsJSON         string    `json:"region_stats_json"`
	DiffChipsJSON           string    `json:"diff_chips_json"`
	BlockedLockedFieldsJSON string    `json:"blocked_locked_fields_json"`
	ClampedFieldsJSON       string    `json:"clamped_fields_json"`
	PreviewKey              string    `json:"preview_key"`
	CompareKey              string    `json:"compare_key"`
	ExpiresAt               time.Time `json:"expires_at"`
	CreatedAt               time.Time `json:"created_at"`
}

type TasteProfile struct {
	ID        string    `json:"id"`
	TenantID  string    `json:"tenant_id"`
	ProjectID string    `json:"project_id"` // "" means tenant-wide default
	Content   string    `json:"content"`
	UpdatedAt time.Time `json:"updated_at"`
}
