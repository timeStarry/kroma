package harness

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"kroma/server/internal/engine"
)

const (
	RouteRuleFast   = "rule_fast"   // Tier 0a: 0 LLM token, <50ms local deterministic
	RouteFastDelta  = "fast_delta"  // Tier 0b: 0 vision token, lightweight text model
	RouteStandard   = "standard"    // Tier 1: bounded VLM <= 2 vision calls
	RouteVariants   = "variants"    // Tier 1: 2-3 candidate variants -> AWAITING_SELECTION
	RouteReference  = "reference"   // Tier 1: reference transfer + VLM refine
	RouteBatchAudit = "batch_audit" // Tier 2: batch outlier 3x3 contact sheet audit
)

// Budget strictly enforces the per-mode bounded execution limits in HARNESS.md Section 2.
type Budget struct {
	MaxVLMVisionCalls int           `json:"max_vlm_vision_calls"`
	MaxTotalLLMCalls  int           `json:"max_total_llm_calls"`
	MaxToolSteps      int           `json:"max_tool_steps"`
	WallTimeout       time.Duration `json:"wall_timeout_ns"`
	ReserveQuotaUnits int64         `json:"reserve_quota_units"`
}

func BudgetForRoute(route string) Budget {
	switch route {
	case RouteRuleFast:
		return Budget{MaxVLMVisionCalls: 0, MaxTotalLLMCalls: 0, MaxToolSteps: 1, WallTimeout: 2 * time.Second, ReserveQuotaUnits: 0}
	case RouteFastDelta:
		return Budget{MaxVLMVisionCalls: 0, MaxTotalLLMCalls: 2, MaxToolSteps: 3, WallTimeout: 10 * time.Second, ReserveQuotaUnits: 25}
	case RouteVariants:
		return Budget{MaxVLMVisionCalls: 1, MaxTotalLLMCalls: 2, MaxToolSteps: 3, WallTimeout: 20 * time.Second, ReserveQuotaUnits: 80}
	case RouteReference:
		return Budget{MaxVLMVisionCalls: 2, MaxTotalLLMCalls: 4, MaxToolSteps: 7, WallTimeout: 30 * time.Second, ReserveQuotaUnits: 120}
	case RouteBatchAudit:
		return Budget{MaxVLMVisionCalls: 1, MaxTotalLLMCalls: 2, MaxToolSteps: 4, WallTimeout: 30 * time.Second, ReserveQuotaUnits: 100}
	default: // standard
		return Budget{MaxVLMVisionCalls: 2, MaxTotalLLMCalls: 4, MaxToolSteps: 6, WallTimeout: 25 * time.Second, ReserveQuotaUnits: 100}
	}
}

// RuleAction describes a Tier 0a deterministic local edit executed with 0 LLM tokens.
type RuleAction struct {
	Kind       string  `json:"kind"` // undo | reset | remove_grain | set_look | single_axis
	Field      string  `json:"field,omitempty"`
	OpMode     string  `json:"op_mode,omitempty"` // patch | delta
	FloatVal   float64 `json:"float_val,omitempty"`
	StringVal  string  `json:"string_val,omitempty"`
	Summary    string  `json:"summary"`
}

// RouteDecision captures the 4-tier routing decision and deterministic metadata.
type RouteDecision struct {
	Route      string      `json:"route"`
	Tier       string      `json:"tier"` // tier_0a | tier_0b | tier_1 | tier_2
	Reason     string      `json:"reason"`
	RuleAction *RuleAction `json:"rule_action,omitempty"`
	Budget     Budget      `json:"budget"`
}

var (
	colorCastKeywords = []string{
		"太黄", "偏黄", "发黄", "蜡黄", "太绿", "发绿", "偏绿", "发青", "偏青",
		"偏红", "发红", "偏紫", "发紫", "发灰", "发脏", "脏", "偏色", "色偏",
		"惨白", "死白", "死黑", "去黄", "去绿", "去青", "肤色怪", "气色差",
		"too yellow", "yellowish", "greenish", "muddy", "color cast", "off color", "tinted",
	}

	crossVersionPatterns = []*regexp.Regexp{
		regexp.MustCompile(`第[一二三四五1-5]版`),
		regexp.MustCompile(`上一版|前[一两]版|之前那版|原版|最初那版`),
		regexp.MustCompile(`保留.{0,10}(通透|质感|皮肤|肤色|层次|高光|色彩|氛围|感觉)`),
		regexp.MustCompile(`结合.{0,8}版|回到.{0,8}但`),
		regexp.MustCompile(`(?i)(first|previous|earlier|v\d+)\s+version`),
		regexp.MustCompile(`(?i)keep\s+.{0,20}\s+from`),
	}

	variantsRegex = regexp.MustCompile(`(?i)([23两三多几]\s*个?.{0,8}(方案|风格|版本)|多方案|对比方案|方案对比|盲选|variants|multiple\s+options|[23]\s+options)`)

	complexAestheticKeywords = []string{
		"电影", "日系", "港风", "森系", "胶片", "复古", "赛博", "杂志", "高端", "欧美",
		"王家卫", "情绪", "氛围", "定调", "质感", "风格", "大片", "糖水", "油画", "黑白",
		"cinematic", "editorial", "vintage", "moody", "film look", "aesthetic", "cyberpunk", "monochrome",
	}

	fastDeltaRegex = regexp.MustCompile(`(?i)(天空|肤色|皮肤|主体|背景|绿植|高光|阴影|暗部|亮部|曝光|亮度|明度|对比度|清晰度|去雾|饱和度|自然饱和|锐化|颗粒|稍微亮|再亮|更亮|稍微暗|再暗|更暗|sky|skin|subject|background|highlights|shadows|exposure|brightness|contrast|clarity|dehaze|saturation|vibrance|sharpness|brighter|darker)`)
	fastDeltaModRe = regexp.MustCompile(`(?i)(一点|稍微|略微|微调|柔和|压暗|提亮|拉起来|收一点|降一点|加一点|减一点|增强|减弱|更亮|更暗|再暗|再亮|slightly|a bit|softer|darker|brighter|less|more)`)

	singleAxisPatterns = []struct {
		re      *regexp.Regexp
		field   string
		cnName  string
		absHint bool // true if bare unsigned value means absolute patch (e.g. temp 5600K)
	}{
		{regexp.MustCompile(`(?i)^(?:曝光|exposure)\s*([+-]?\d+(?:\.\d+)?)\s*(?:ev)?$`), "tone.exposure", "曝光", false},
		{regexp.MustCompile(`(?i)^(?:色温|temp|temperature)\s*([+-]?\d+(?:\.\d+)?)\s*k?$`), "wb.temp", "色温", true},
		{regexp.MustCompile(`(?i)^(?:色调|tint)\s*([+-]?\d+(?:\.\d+)?)$`), "wb.tint", "色调", false},
		{regexp.MustCompile(`(?i)^(?:对比度|contrast)\s*([+-]?\d+(?:\.\d+)?)$`), "tone.contrast", "对比度", false},
		{regexp.MustCompile(`(?i)^(?:高光|highlights)\s*([+-]?\d+(?:\.\d+)?)$`), "tone.highlights", "高光", false},
		{regexp.MustCompile(`(?i)^(?:阴影|shadows)\s*([+-]?\d+(?:\.\d+)?)$`), "tone.shadows", "阴影", false},
		{regexp.MustCompile(`(?i)^(?:白色|whites)\s*([+-]?\d+(?:\.\d+)?)$`), "tone.whites", "白色", false},
		{regexp.MustCompile(`(?i)^(?:黑色|blacks)\s*([+-]?\d+(?:\.\d+)?)$`), "tone.blacks", "黑色", false},
		{regexp.MustCompile(`(?i)^(?:去雾|dehaze)\s*([+-]?\d+(?:\.\d+)?)$`), "presence.dehaze", "去雾", false},
		{regexp.MustCompile(`(?i)^(?:清晰度|clarity)\s*([+-]?\d+(?:\.\d+)?)$`), "presence.clarity", "清晰度", false},
		{regexp.MustCompile(`(?i)^(?:自然饱和|自然饱和度|vibrance)\s*([+-]?\d+(?:\.\d+)?)$`), "color.vibrance", "自然饱和度", false},
		{regexp.MustCompile(`(?i)^(?:饱和度|saturation)\s*([+-]?\d+(?:\.\d+)?)$`), "color.saturation", "饱和度", false},
		{regexp.MustCompile(`(?i)^(?:锐化|sharpness)\s*([+-]?\d+(?:\.\d+)?)$`), "detail.sharpness", "锐化", false},
		{regexp.MustCompile(`(?i)^(?:颗粒|grain)\s*([+-]?\d+(?:\.\d+)?)$`), "grain.amount", "颗粒", true},
	}

	lookAliases = map[string][]string{
		"fuji_classic_chrome":   {"富士经典正片", "classic chrome", "fuji_classic_chrome"},
		"fuji_classic_neg":      {"富士经典负片", "经典负片", "classic neg", "fuji_classic_neg"},
		"kodak_portra_400":      {"柯达 portra 400", "柯达portra400", "portra 400", "portra400", "kodak_portra_400"},
		"kodak_gold_200":        {"柯达金 200", "柯达金200", "kodak gold", "kodak_gold_200"},
		"japanese_airy":         {"日系空气清透", "日系空气", "japanese_airy"},
		"cinematic_teal_orange": {"电影青橙", "cinematic_teal_orange"},
		"nordic_muted":          {"北欧极简低饱", "北欧极简", "nordic_muted"},
		"editorial_clean":       {"商业杂志净透", "商业净透", "editorial_clean"},
		"moody_emerald":         {"深邃森系暗调", "森系暗调", "moody_emerald"},
		"leica_monochrome":      {"徕卡高反差黑白", "徕卡黑白", "leica monochrome", "leica_monochrome"},
	}
)

// ClassifyIntent implements the 4-tier cost & latency router defined in HARNESS.md.
// Critical invariant: color cast complaints ("太黄/发绿/脏/偏色") and cross-version
// references ("保留第一版...") MUST ALWAYS escalate to Tier 1 VLM and NEVER enter Tier 0b.
func ClassifyIntent(prompt, mode, refAssetID string, looks []engine.LookInfo) RouteDecision {
	cleanPrompt := strings.TrimSpace(prompt)
	lower := strings.ToLower(cleanPrompt)

	// Explicit mode overrides
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case RouteBatchAudit:
		return RouteDecision{Route: RouteBatchAudit, Tier: "tier_2", Reason: "explicit batch_audit mode", Budget: BudgetForRoute(RouteBatchAudit)}
	case RouteReference:
		return RouteDecision{Route: RouteReference, Tier: "tier_1", Reason: "explicit reference mode", Budget: BudgetForRoute(RouteReference)}
	case RouteVariants:
		return RouteDecision{Route: RouteVariants, Tier: "tier_1", Reason: "explicit variants mode", Budget: BudgetForRoute(RouteVariants)}
	case RouteStandard:
		return RouteDecision{Route: RouteStandard, Tier: "tier_1", Reason: "explicit standard mode", Budget: BudgetForRoute(RouteStandard)}
	}
	if refAssetID != "" {
		return RouteDecision{Route: RouteReference, Tier: "tier_1", Reason: "reference asset attached", Budget: BudgetForRoute(RouteReference)}
	}

	// Escalation guard #1: color cast / hue complaints MUST go to Tier 1 VLM.
	if hasColorCastComplaint(lower) {
		return RouteDecision{
			Route:  RouteStandard,
			Tier:   "tier_1",
			Reason: "escalated to VLM: color cast diagnosis requires visual perception",
			Budget: BudgetForRoute(RouteStandard),
		}
	}

	// Escalation guard #2: cross-version references MUST go to Tier 1 VLM (with inspect_history).
	if hasCrossVersionReference(cleanPrompt) {
		return RouteDecision{
			Route:  RouteStandard,
			Tier:   "tier_1",
			Reason: "escalated to VLM: cross-version reference requires history inspection and visual verification",
			Budget: BudgetForRoute(RouteStandard),
		}
	}

	// Multi-variant request detection
	if variantsRegex.MatchString(cleanPrompt) {
		return RouteDecision{
			Route:  RouteVariants,
			Tier:   "tier_1",
			Reason: "multi-variant proposal requested",
			Budget: BudgetForRoute(RouteVariants),
		}
	}

	// Tier 0a: Deterministic local rule fast-path (0 LLM tokens, <50ms)
	if act := matchTier0aRule(cleanPrompt, lower, looks); act != nil {
		return RouteDecision{
			Route:      RouteRuleFast,
			Tier:       "tier_0a",
			Reason:     "deterministic local rule matched (" + act.Kind + ")",
			RuleAction: act,
			Budget:     BudgetForRoute(RouteRuleFast),
		}
	}

	// Tier 0b: fast_delta (0 vision tokens, lightweight text model)
	// Only for short, clear single-axis / single-region incremental nudges with zero aesthetic/cast complexity.
	if isEligibleFastDelta(cleanPrompt, lower) {
		return RouteDecision{
			Route:  RouteFastDelta,
			Tier:   "tier_0b",
			Reason: "single-axis/region incremental delta (0 vision tokens)",
			Budget: BudgetForRoute(RouteFastDelta),
		}
	}

	// Default safe fallback: Tier 1 standard VLM
	return RouteDecision{
		Route:  RouteStandard,
		Tier:   "tier_1",
		Reason: "aesthetic grading requires visual perception",
		Budget: BudgetForRoute(RouteStandard),
	}
}

func hasColorCastComplaint(lower string) bool {
	for _, kw := range colorCastKeywords {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

func hasCrossVersionReference(prompt string) bool {
	for _, re := range crossVersionPatterns {
		if re.MatchString(prompt) {
			return true
		}
	}
	return false
}

func matchTier0aRule(prompt, lower string, looks []engine.LookInfo) *RuleAction {
	trimmed := strings.Trim(lower, " 。.!！?？,，")

	// 1. Pure Undo
	switch trimmed {
	case "撤销", "撤回", "undo", "回到上一版", "退回上一步", "退回上一版", "上一步":
		return &RuleAction{Kind: "undo", Summary: "撤销至上一版本"}
	}

	// 2. Pure Reset
	switch trimmed {
	case "复位", "重置", "恢复原图", "恢复原片", "还原原片", "还原原图", "全部复位", "reset":
		return &RuleAction{Kind: "reset", Summary: "复位全部参数至原片"}
	}

	// 3. Pure Remove Grain
	switch trimmed {
	case "去颗粒", "去掉颗粒", "关闭颗粒", "不要颗粒", "取消颗粒", "remove grain", "no grain":
		return &RuleAction{Kind: "remove_grain", Field: "grain.amount", OpMode: "patch", FloatVal: 0, Summary: "关闭胶片颗粒"}
	}

	// 4. Explicit Single-Axis Numeric Command
	for _, pat := range singleAxisPatterns {
		m := pat.re.FindStringSubmatch(strings.Trim(prompt, " 。.!！"))
		if len(m) == 2 {
			valStr := m[1]
			v, err := strconv.ParseFloat(valStr, 64)
			if err != nil {
				continue
			}
			opMode := "delta"
			if pat.absHint && !strings.HasPrefix(valStr, "+") && !strings.HasPrefix(valStr, "-") {
				opMode = "patch"
			}
			// Also if wb.temp >= 2000 without sign, definitely patch
			if pat.field == "wb.temp" && v >= 2000 {
				opMode = "patch"
			}
			return &RuleAction{
				Kind:     "single_axis",
				Field:    pat.field,
				OpMode:   opMode,
				FloatVal: v,
				Summary:  pat.cnName + " " + valStr,
			}
		}
	}

	// 5. Pure Look Switch (only if short command without extra styling requirements)
	if len([]rune(trimmed)) <= 24 && !strings.ContainsAny(trimmed, "，,但同时并且另外再") {
		prefixes := []string{"换", "切换", "套用", "应用", "使用", "用", "换成", "改为", "switch to ", "apply ", "use "}
		candidate := trimmed
		hasSwitchVerb := false
		for _, pre := range prefixes {
			if strings.HasPrefix(candidate, pre) {
				candidate = strings.TrimSpace(strings.TrimPrefix(candidate, pre))
				hasSwitchVerb = true
				break
			}
		}
		if hasSwitchVerb || strings.HasPrefix(candidate, "fuji_") || strings.HasPrefix(candidate, "kodak_") || strings.HasPrefix(candidate, "leica_") {
			for id, aliases := range lookAliases {
				for _, al := range aliases {
					if candidate == al {
						return &RuleAction{
							Kind:      "set_look",
							Field:     "look.look_id",
							OpMode:    "patch",
							StringVal: id,
							Summary:   "切换风格 " + id,
						}
					}
				}
			}
			for _, lk := range looks {
				if candidate == strings.ToLower(lk.ID) || candidate == strings.ToLower(lk.Name) {
					return &RuleAction{
						Kind:      "set_look",
						Field:     "look.look_id",
						OpMode:    "patch",
						StringVal: lk.ID,
						Summary:   "切换风格 " + lk.Name,
					}
				}
			}
		}
	}

	return nil
}

func isEligibleFastDelta(prompt, lower string) bool {
	if len([]rune(prompt)) == 0 || len([]rune(prompt)) > 36 {
		return false
	}
	for _, kw := range complexAestheticKeywords {
		if strings.Contains(lower, kw) {
			return false
		}
	}
	// Reject multi-clause compound requests
	if strings.Count(prompt, "，")+strings.Count(prompt, ",")+strings.Count(prompt, "；")+strings.Count(prompt, ";") >= 2 {
		return false
	}
	return fastDeltaRegex.MatchString(prompt) && fastDeltaModRe.MatchString(prompt)
}

// ComputeExemptions determines Critic v2 exemptions STRICTLY on the Go server from
// explicit user intent and target Look monochrome metadata — NEVER from LLM arguments.
func ComputeExemptions(prompt string, lookID *string, isLookMono bool) engine.CriticExemptions {
	lower := strings.ToLower(prompt)
	var ex engine.CriticExemptions

	highKeyKWs := []string{"高调", "日系过曝", "过曝感", "日系空气", "high key", "high-key", "overexposed airy"}
	for _, kw := range highKeyKWs {
		if strings.Contains(lower, kw) {
			ex.HighKey = true
			break
		}
	}

	lowKeyKWs := []string{"暗调", "黑金", "低调", "深邃暗部", "暗黑情绪", "low key", "low-key", "moody dark"}
	for _, kw := range lowKeyKWs {
		if strings.Contains(lower, kw) {
			ex.LowKey = true
			break
		}
	}

	monoKWs := []string{"黑白", "单色", "银盐", "monochrome", "black and white", "b&w"}
	if isLookMono || (lookID != nil && *lookID == "leica_monochrome") {
		ex.Monochrome = true
	} else {
		for _, kw := range monoKWs {
			if strings.Contains(lower, kw) {
				ex.Monochrome = true
				break
			}
		}
	}

	neonKWs := []string{"赛博", "霓虹", "cyberpunk", "neon"}
	for _, kw := range neonKWs {
		if strings.Contains(lower, kw) {
			ex.NeonCyber = true
			break
		}
	}
	return ex
}
