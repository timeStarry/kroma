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
		return Budget{MaxVLMVisionCalls: 0, MaxTotalLLMCalls: 0, MaxToolSteps: 1, WallTimeout: 5 * time.Second, ReserveQuotaUnits: 0}
	case RouteFastDelta:
		return Budget{MaxVLMVisionCalls: 0, MaxTotalLLMCalls: 2, MaxToolSteps: 3, WallTimeout: 35 * time.Second, ReserveQuotaUnits: 25}
	case RouteVariants:
		return Budget{MaxVLMVisionCalls: 1, MaxTotalLLMCalls: 3, MaxToolSteps: 4, WallTimeout: 90 * time.Second, ReserveQuotaUnits: 80}
	case RouteReference:
		return Budget{MaxVLMVisionCalls: 2, MaxTotalLLMCalls: 4, MaxToolSteps: 7, WallTimeout: 90 * time.Second, ReserveQuotaUnits: 120}
	case RouteBatchAudit:
		return Budget{MaxVLMVisionCalls: 1, MaxTotalLLMCalls: 2, MaxToolSteps: 4, WallTimeout: 90 * time.Second, ReserveQuotaUnits: 100}
	default: // standard
		return Budget{MaxVLMVisionCalls: 2, MaxTotalLLMCalls: 4, MaxToolSteps: 6, WallTimeout: 90 * time.Second, ReserveQuotaUnits: 100}
	}
}

// RuleAction describes a Tier 0a deterministic local edit executed with 0 LLM tokens.
type RuleAction struct {
	Kind      string  `json:"kind"` // undo | reset | rollback_version | auto_baseline | remove_grain | remove_look | set_look | set_crop | rotate_90 | single_axis
	Field     string  `json:"field,omitempty"`
	OpMode    string  `json:"op_mode,omitempty"` // patch | delta
	FloatVal  float64 `json:"float_val,omitempty"`
	IntVal    int     `json:"int_val,omitempty"`
	StringVal string  `json:"string_val,omitempty"`
	Summary   string  `json:"summary"`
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

	openEndedAutoKeywords = []string{
		"你看着办", "看着办", "看着调", "随便调", "自动修", "一键精修", "帮我修", "auto grade",
	}

	fastDeltaRegex = regexp.MustCompile(`(?i)(天空|肤色|皮肤|主体|背景|绿植|高光|阴影|暗部|亮部|曝光|亮度|明度|对比度|清晰度|去雾|饱和度|自然饱和|锐化|颗粒|稍微亮|再亮|更亮|稍微暗|再暗|更暗|sky|skin|subject|background|highlights|shadows|exposure|brightness|contrast|clarity|dehaze|saturation|vibrance|sharpness|brighter|darker)`)
	fastDeltaModRe = regexp.MustCompile(`(?i)(一点|稍微|略微|微调|柔和|压暗|提亮|拉起来|收一点|降一点|加一点|减一点|增强|减弱|更亮|更暗|再暗|再亮|slightly|a bit|softer|darker|brighter|less|more)`)

	pureRollbackRe = regexp.MustCompile(`(?i)^(?:回到|切回|切换回|恢复到|恢复|返回|退回|switch\s+to|back\s+to)\s*(?:原版|原片|最初那?版|v0|第\s*([一二三四五六七八九十\d]+)\s*版|v\s*(\d+))$`)

	spokenAxisPatterns = []struct {
		re     *regexp.Regexp
		field  string
		cnName string
		absDef bool
	}{
		{regexp.MustCompile(`(?i)^(?:曝光|exposure)\s*(?:(加|增加|提|提高|减|减少|降低|调到|设为|调为|调至|设置为)|([+-]))?\s*(\d+(?:\.\d+)?)\s*(?:ev)?$`), "tone.exposure", "曝光", false},
		{regexp.MustCompile(`(?i)^(?:色温|temp|temperature)\s*(?:(加|增加|提|提高|减|减少|降低|调到|设为|调为|调至|设置为)|([+-]))?\s*(\d+(?:\.\d+)?)\s*k?$`), "wb.temp", "色温", true},
		{regexp.MustCompile(`(?i)^(?:色调|tint)\s*(?:(加|增加|提|提高|减|减少|降低|调到|设为|调为|调至|设置为)|([+-]))?\s*(\d+(?:\.\d+)?)$`), "wb.tint", "色调", false},
		{regexp.MustCompile(`(?i)^(?:对比度|contrast)\s*(?:(加|增加|提|提高|减|减少|降低|调到|设为|调为|调至|设置为)|([+-]))?\s*(\d+(?:\.\d+)?)$`), "tone.contrast", "对比度", false},
		{regexp.MustCompile(`(?i)^(?:高光|highlights)\s*(?:(加|增加|提|提高|减|减少|降低|压|调到|设为|调为|调至|设置为)|([+-]))?\s*(\d+(?:\.\d+)?)$`), "tone.highlights", "高光", false},
		{regexp.MustCompile(`(?i)^(?:阴影|shadows)\s*(?:(加|增加|提高|提|减|减少|降低|压|调到|设为|调为|调至|设置为)|([+-]))?\s*(\d+(?:\.\d+)?)$`), "tone.shadows", "阴影", false},
		{regexp.MustCompile(`(?i)^(?:白色|whites)\s*(?:(加|增加|提|提高|减|减少|降低|调到|设为|调为|调至|设置为)|([+-]))?\s*(\d+(?:\.\d+)?)$`), "tone.whites", "白色", false},
		{regexp.MustCompile(`(?i)^(?:黑色|blacks)\s*(?:(加|增加|提|提高|减|减少|降低|调到|设为|调为|调至|设置为)|([+-]))?\s*(\d+(?:\.\d+)?)$`), "tone.blacks", "黑色", false},
		{regexp.MustCompile(`(?i)^(?:去雾|dehaze)\s*(?:(加|增加|提|提高|减|减少|降低|调到|设为|调为|调至|设置为)|([+-]))?\s*(\d+(?:\.\d+)?)$`), "presence.dehaze", "去雾", false},
		{regexp.MustCompile(`(?i)^(?:清晰度|clarity)\s*(?:(加|增加|提|提高|减|减少|降低|调到|设为|调为|调至|设置为)|([+-]))?\s*(\d+(?:\.\d+)?)$`), "presence.clarity", "清晰度", false},
		{regexp.MustCompile(`(?i)^(?:自然饱和度?|vibrance)\s*(?:(加|增加|提|提高|减|减少|降低|调到|设为|调为|调至|设置为)|([+-]))?\s*(\d+(?:\.\d+)?)$`), "color.vibrance", "自然饱和度", false},
		{regexp.MustCompile(`(?i)^(?:饱和度|saturation)\s*(?:(加|增加|提|提高|减|减少|降低|调到|设为|调为|调至|设置为)|([+-]))?\s*(\d+(?:\.\d+)?)$`), "color.saturation", "饱和度", false},
		{regexp.MustCompile(`(?i)^(?:锐化|sharpness)\s*(?:(加|增加|提|提高|减|减少|降低|调到|设为|调为|调至|设置为)|([+-]))?\s*(\d+(?:\.\d+)?)$`), "detail.sharpness", "锐化", true},
		{regexp.MustCompile(`(?i)^(?:颗粒|grain)\s*(?:(加|增加|提|提高|减|减少|降低|调到|设为|调为|调至|设置为)|([+-]))?\s*(\d+(?:\.\d+)?)$`), "grain.amount", "颗粒", true},
		{regexp.MustCompile(`(?i)^(?:风格强度|滤镜强度|lut\s*强度|look\s*strength)\s*(?:(加|增加|提|提高|减|减少|降低|调到|设为|调为|调至|设置为)|([+-]))?\s*(\d+(?:\.\d+)?)\s*%?$`), "look.strength", "风格强度", true},
	}

	rotateRe = regexp.MustCompile(`(?i)^(?:(顺时针|右转|向右|逆时针|左转|向左)?\s*(?:旋转|转)\s*(90|180|270)\s*度?|(右转|左转)\s*(90|180|270)\s*度?)$`)
	cropRe   = regexp.MustCompile(`(?i)^(?:裁成|裁剪成|裁剪为|裁剪|crop(?:\s+to)?)\s*(1:1|4:5|3:2|4:3|16:9|9:16|原比例|original)$`)
	uncropRe = regexp.MustCompile(`(?i)^(?:取消裁剪|恢复裁剪|重置裁剪|uncrop|reset\s+crop)$`)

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
	case "baseline":
		return RouteDecision{
			Route:  RouteRuleFast,
			Tier:   "tier_0a",
			Reason: "explicit deterministic optical baseline mode (0 LLM tokens)",
			RuleAction: &RuleAction{
				Kind:    "auto_baseline",
				Summary: "光学自动纠偏（曝光 / 白平衡 / 高感降噪）",
			},
			Budget: BudgetForRoute(RouteRuleFast),
		}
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

	// Tier 0a PURE undo / history rollback ("撤销" / "回到上一版" / "回到第一版" / "切回v1" / "恢复原版"
	// WITHOUT compound retention clauses) checked BEFORE cross-version escalation guard so simple rollbacks take <50ms & 0 LLM tokens!
	if rb := matchPureRollbackRule(cleanPrompt); rb != nil {
		return RouteDecision{
			Route:      RouteRuleFast,
			Tier:       "tier_0a",
			Reason:     "deterministic local rule matched (" + rb.Kind + ")",
			RuleAction: rb,
			Budget:     BudgetForRoute(RouteRuleFast),
		}
	}

	// Escalation guard #2: compound cross-version references ("太黄了保留第一版通透", "回到第一版但保留暗部") MUST go to Tier 1 VLM.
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

func matchPureRollbackRule(prompt string) *RuleAction {
	trimmed := strings.Trim(strings.TrimSpace(prompt), " 。.!！?？,，")
	lower := strings.ToLower(trimmed)
	// Any compound clause MUST escalate to Tier 1 VLM (not pure rollback/undo)
	compoundTokens := []string{"但", "保留", "同时", "并且", "结合", "加上", "减去", "压", "提", "keep", "while", "but", "and", "，", ","}
	for _, tok := range compoundTokens {
		if strings.Contains(lower, tok) {
			return nil
		}
	}
	// Pure undo / step-back to previous version
	switch lower {
	case "撤销", "撤回", "undo", "回到上一版", "切回上一版", "返回上一版", "退回上一步", "退回上一版", "上一步":
		return &RuleAction{Kind: "undo", Summary: "撤销至上一版本"}
	}
	m := pureRollbackRe.FindStringSubmatch(trimmed)
	if m == nil {
		return nil
	}
	if m[1] == "" && m[2] == "" {
		return &RuleAction{Kind: "rollback_version", IntVal: 0, Summary: "切回原片版本 (v0)"}
	}
	rawNum := m[1]
	if rawNum == "" {
		rawNum = m[2]
	}
	idx := parseChineseOrArabicInt(rawNum)
	if idx < 0 {
		return nil
	}
	return &RuleAction{Kind: "rollback_version", IntVal: idx, Summary: "切回第 " + strconv.Itoa(idx) + " 版"}
}

func parseChineseOrArabicInt(s string) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	cn := map[string]int{"零": 0, "一": 1, "二": 2, "两": 2, "三": 3, "四": 4, "五": 5, "六": 6, "七": 7, "八": 8, "九": 9, "十": 10}
	if v, ok := cn[s]; ok {
		return v
	}
	return -1
}

func matchTier0aRule(prompt, lower string, looks []engine.LookInfo) *RuleAction {
	trimmed := strings.Trim(lower, " 。.!！?？,，")
	trimmedOrig := strings.Trim(strings.TrimSpace(prompt), " 。.!！?？,，")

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

	// 2b. Deterministic Optical Auto-Baseline (0 LLM tokens, 0 quota)
	switch trimmed {
	case "光学自动纠偏", "自动纠偏", "一键光学纠偏", "一键纠偏", "auto baseline", "auto enhance baseline":
		return &RuleAction{Kind: "auto_baseline", Summary: "光学自动纠偏（曝光 / 白平衡 / 高感降噪）"}
	}

	// 3. Pure Remove Grain
	switch trimmed {
	case "去颗粒", "去掉颗粒", "关闭颗粒", "不要颗粒", "取消颗粒", "remove grain", "no grain":
		return &RuleAction{Kind: "remove_grain", Field: "grain.amount", OpMode: "patch", FloatVal: 0, Summary: "关闭胶片颗粒"}
	}

	// 4. Pure Remove Look
	switch trimmed {
	case "去掉风格", "取消风格", "清除风格", "移除风格", "关闭风格", "不要风格", "去掉lut", "关闭lut", "remove look", "no look":
		return &RuleAction{Kind: "remove_look", Field: "look.look_id", OpMode: "patch", Summary: "移除风格 LUT"}
	}

	// 5. Pure Rotate 90/180/270
	if m := rotateRe.FindStringSubmatch(trimmedOrig); m != nil {
		dir := m[1]
		degStr := m[2]
		if degStr == "" {
			dir = m[3]
			degStr = m[4]
		}
		deg, _ := strconv.Atoi(degStr)
		if deg == 0 {
			deg = 90
		}
		if dir == "逆时针" || dir == "左转" || dir == "向左" {
			deg = (360 - deg%360) % 360
		}
		return &RuleAction{
			Kind:     "rotate_90",
			Field:    "geometry.rotate_90",
			OpMode:   "delta",
			IntVal:   deg,
			FloatVal: float64(deg),
			Summary:  "旋转 " + strconv.Itoa(deg) + "°",
		}
	}

	// 6. Pure Aspect Crop / Uncrop
	if uncropRe.MatchString(trimmedOrig) {
		return &RuleAction{Kind: "set_crop", StringVal: "original", Summary: "恢复原始裁剪"}
	}
	if m := cropRe.FindStringSubmatch(trimmedOrig); m != nil {
		preset := strings.ToLower(m[1])
		if preset == "原比例" {
			preset = "original"
		}
		return &RuleAction{Kind: "set_crop", StringVal: preset, Summary: "裁剪比例 " + preset}
	}

	// 7. Explicit & Spoken Single-Axis Numeric Commands
	for _, pat := range spokenAxisPatterns {
		m := pat.re.FindStringSubmatch(trimmedOrig)
		if len(m) == 4 {
			verb := m[1]
			sign := m[2]
			val, err := strconv.ParseFloat(m[3], 64)
			if err != nil {
				continue
			}
			opMode := "delta"
			isExplicitRelative := false
			switch verb {
			case "调到", "设为", "调为", "调至", "设置为":
				opMode = "patch"
			case "减", "减少", "降低", "压":
				opMode = "delta"
				val = -val
				isExplicitRelative = true
			case "加", "增加", "提", "提高":
				opMode = "delta"
				isExplicitRelative = true
			default:
				if sign == "-" {
					opMode = "delta"
					val = -val
					isExplicitRelative = true
				} else if sign == "+" {
					opMode = "delta"
					isExplicitRelative = true
				} else if pat.absDef {
					opMode = "patch"
				}
			}
			if pat.field == "wb.temp" && val >= 2000 && !isExplicitRelative {
				opMode = "patch"
			}
			return &RuleAction{
				Kind:     "single_axis",
				Field:    pat.field,
				OpMode:   opMode,
				FloatVal: val,
				Summary:  pat.cnName + " " + m[1] + m[2] + m[3],
			}
		}
	}

	// 8. Pure Look Switch (built-in + tenant custom looks)
	if len([]rune(trimmed)) <= 32 && !strings.ContainsAny(trimmed, "，,但同时并且另外再") {
		prefixes := []string{"换成", "切换成", "切换为", "切换到", "切换", "换", "套用", "应用", "使用", "用", "改为", "switch to ", "apply ", "use "}
		candidate := trimmed
		hasSwitchVerb := false
		for _, pre := range prefixes {
			if strings.HasPrefix(candidate, pre) {
				candidate = strings.TrimSpace(strings.TrimPrefix(candidate, pre))
				hasSwitchVerb = true
				break
			}
		}
		if hasSwitchVerb || strings.HasPrefix(candidate, "fuji_") || strings.HasPrefix(candidate, "kodak_") || strings.HasPrefix(candidate, "leica_") || strings.HasPrefix(candidate, "custom:") {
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
				if candidate == strings.ToLower(lk.ID) || candidate == strings.ToLower(lk.Name) ||
					strings.TrimPrefix(strings.ToLower(lk.ID), "custom:") == candidate {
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
	for _, kw := range openEndedAutoKeywords {
		if strings.Contains(lower, kw) {
			return false
		}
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
// Negated phrases ("不要黑白", "别用高调", "黑白场不要动", "not monochrome") never trigger exemptions.
func ComputeExemptions(prompt string, lookID *string, isLookMono bool) engine.CriticExemptions {
	lower := strings.ToLower(prompt)
	var ex engine.CriticExemptions

	highKeyKWs := []string{"高调", "日系过曝", "过曝感", "日系空气", "high key", "high-key", "overexposed airy"}
	for _, kw := range highKeyKWs {
		if hasPositiveExemptionKeyword(lower, kw) {
			ex.HighKey = true
			break
		}
	}

	lowKeyKWs := []string{"暗调", "黑金", "低调", "深邃暗部", "暗黑情绪", "low key", "low-key", "moody dark"}
	for _, kw := range lowKeyKWs {
		if hasPositiveExemptionKeyword(lower, kw) {
			ex.LowKey = true
			break
		}
	}

	monoKWs := []string{"黑白", "单色", "银盐", "monochrome", "black and white", "b&w"}
	if isLookMono || (lookID != nil && *lookID == "leica_monochrome") {
		ex.Monochrome = true
	} else {
		// Exclude tone-level terms ("黑白场", "黑白点") from monochrome intent matching.
		monoText := strings.ReplaceAll(lower, "黑白场", "   ")
		monoText = strings.ReplaceAll(monoText, "黑白点", "   ")
		for _, kw := range monoKWs {
			if hasPositiveExemptionKeyword(monoText, kw) {
				ex.Monochrome = true
				break
			}
		}
	}

	neonKWs := []string{"赛博", "霓虹", "cyberpunk", "neon"}
	for _, kw := range neonKWs {
		if hasPositiveExemptionKeyword(lower, kw) {
			ex.NeonCyber = true
			break
		}
	}
	return ex
}

// hasPositiveExemptionKeyword checks whether kw appears in lower without an immediate
// negation prefix (e.g., 不要/别/勿/非/避免/不用/no /not ) or suffix (e.g., 不要动/别动).
func hasPositiveExemptionKeyword(lower, kw string) bool {
	negTokens := []string{
		"不要", "别", "勿", "非", "不是", "不用", "避免", "禁止", "取消", "去掉", "不想要", "不想",
		"not ", "no ", "avoid ", "without ", "never ", "don't ", "dont ",
	}
	transitionTokens := []string{"而是", "改为", "改成", "换成", "转为", "变成", "instead ", "but "}
	negSuffixes := []string{"不要动", "别动", "不动", "不要变", "别变", "锁定"}

	offset := 0
	for {
		idx := strings.Index(lower[offset:], kw)
		if idx < 0 {
			return false
		}
		absIdx := offset + idx
		// Isolate clause before keyword (up to nearest clause separator or positive transition)
		before := lower[:absIdx]
		if sep := strings.LastIndexAny(before, "，,。.;；!！?？\n"); sep >= 0 {
			before = before[sep+1:]
		}
		for _, tr := range transitionTokens {
			if ti := strings.LastIndex(before, tr); ti >= 0 {
				before = before[ti+len(tr):]
			}
		}
		// Inspect immediate window preceding the keyword (last ~8 runes)
		beforeRunes := []rune(before)
		window := before
		if len(beforeRunes) > 8 {
			window = string(beforeRunes[len(beforeRunes)-8:])
		}
		negated := false
		for _, neg := range negTokens {
			if strings.Contains(window, neg) {
				negated = true
				break
			}
		}
		if !negated {
			after := strings.TrimSpace(lower[absIdx+len(kw):])
			for _, ns := range negSuffixes {
				if strings.HasPrefix(after, ns) {
					negated = true
					break
				}
			}
		}
		if !negated {
			return true
		}
		offset = absIdx + len(kw)
	}
}
