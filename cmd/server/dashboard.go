package main

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ============================================================================
// 仪表盘（Dashboards）——自定义可视化 + 导入 Grafana 看板。
//
// 面板查询走 VM（Prometheus 兼容），复用前端 Canvas 图表引擎渲染。布局按 Grafana
// 24 栏 gridPos 忠实还原（导入的看板不走样），自定义编辑用「宽度栏数 + 高度 + 排序」。
// 模板变量（$job/$instance…）在查询前于服务端替换，label_values(...) 经 VM 标签 API 解析。
// ============================================================================

// DashAppearance 是看板级外观（Logo / 背景图 / 背景色）；图片只存站内资产 URL。
type DashAppearance struct {
	LogoURL         string  `json:"logo_url,omitempty"`
	BackgroundURL   string  `json:"background_url,omitempty"`
	BackgroundColor string  `json:"background_color,omitempty"` // #RGB / #RRGGBB / #RRGGBBAA / rgb() / rgba()
	BackgroundFit   string  `json:"background_fit,omitempty"`   // cover | contain | repeat
	PanelOpacity    float64 `json:"panel_opacity,omitempty"`    // 0.55–1；0 表示未设置
}

// Dashboard 是一个仪表盘。
type Dashboard struct {
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Tags        []string       `json:"tags,omitempty"`
	Vars        []DashVar      `json:"vars,omitempty"`
	Panels      []DashPanel    `json:"panels"`
	DataSource  string         `json:"datasource,omitempty"` // 看板级默认数据源 id（""=内置 VictoriaMetrics）
	Source      string         `json:"source,omitempty"`     // "" | "grafana:<id>" | "import" | "ai"
	Appearance  DashAppearance `json:"appearance,omitempty"`
	Revision    int64          `json:"revision,omitempty"` // 乐观锁版本；每次成功保存递增
	CreatedAt   int64          `json:"created_at"`
	UpdatedAt   int64          `json:"updated_at"`
}

// DashVar 是一个模板变量。
type DashVar struct {
	Name       string   `json:"name"`              // 变量名（不含 $）
	Label      string   `json:"label,omitempty"`   // 显示名
	Type       string   `json:"type"`              // query | custom | constant | textbox
	Query      string   `json:"query,omitempty"`   // type=query：label_values(metric,label) / label_values(label) / 原始 PromQL
	Options    []string `json:"options,omitempty"` // type=custom：候选值
	Current    string   `json:"current,omitempty"` // 当前选中值
	Multi      bool     `json:"multi,omitempty"`
	IncludeAll bool     `json:"include_all,omitempty"`
}

// DashThreshold is one step in a panel color threshold ladder (Grafana-style).
type DashThreshold struct {
	Value float64 `json:"value"`
	Color string  `json:"color"`
}

// DashValueMapping maps raw values to display text/color (Grafana fieldConfig.mappings).
type DashValueMapping struct {
	Type    string   `json:"type"`              // value|range|regex|special
	Value   string   `json:"value,omitempty"`   // value mapping key
	From    *float64 `json:"from,omitempty"`    // range start
	To      *float64 `json:"to,omitempty"`      // range end
	Pattern string   `json:"pattern,omitempty"` // regex
	Special string   `json:"special,omitempty"` // null|nan|null+nan|true|false|empty
	Text    string   `json:"text,omitempty"`    // display text
	Color   string   `json:"color,omitempty"`   // display color
	Index   int      `json:"index,omitempty"`   // Grafana options.index
}

// DashFieldOverride is a simplified Grafana fieldConfig.overrides entry.
type DashFieldOverride struct {
	MatcherID      string           `json:"matcher_id,omitempty"`      // byName|byRegexp|byType|byFrameRefID
	MatcherOptions string           `json:"matcher_options,omitempty"` // name / pattern / type
	Unit           string           `json:"unit,omitempty"`
	Decimals       *int             `json:"decimals,omitempty"`
	Min            *float64         `json:"min,omitempty"`
	Max            *float64         `json:"max,omitempty"`
	NoValue        string           `json:"no_value,omitempty"`
	Options        DashPanelOptions `json:"options,omitempty"` // palette/thresholds/custom chart opts
}

// DashPanelOptions holds commercial BI display settings (sort, palette, legend…).
// Omitted fields keep legacy defaults so existing dashboard JSON stays valid.
type DashPanelOptions struct {
	Sort          string              `json:"sort,omitempty"`     // desc|asc|none
	Limit         int                 `json:"limit,omitempty"`    // Top-N; 0 = type default
	Decimals      *int                `json:"decimals,omitempty"` // overrides panel.Decimals when set
	Palette       string              `json:"palette,omitempty"`  // classic|warm|cool|traffic|mono|custom
	Colors        []string            `json:"colors,omitempty"`   // used when Palette=custom
	Legend        string              `json:"legend,omitempty"`   // top|bottom|right|hidden
	Stacked       bool                `json:"stacked,omitempty"`
	ChartStyle    string              `json:"chart_style,omitempty"` // line|area|bar (timeseries)
	ShowPoints    bool                `json:"show_points,omitempty"`
	Smooth        bool                `json:"smooth,omitempty"`
	Thresholds    []DashThreshold     `json:"thresholds,omitempty"`
	ThresholdMode string              `json:"threshold_mode,omitempty"` // absolute|percentage
	ColorMode     string              `json:"color_mode,omitempty"`     // Grafana color.mode (for fidelity)
	NoValue       string              `json:"no_value,omitempty"`       // empty-value display
	Mappings      []DashValueMapping  `json:"mappings,omitempty"`
	Overrides     []DashFieldOverride `json:"overrides,omitempty"`
	// Grafana custom.* timeseries display knobs
	LineWidth     *float64 `json:"line_width,omitempty"`
	FillOpacity   *float64 `json:"fill_opacity,omitempty"` // 0–100
	PointSize     *float64 `json:"point_size,omitempty"`
	GradientMode  string   `json:"gradient_mode,omitempty"`  // none|opacity|hue|scheme
	AxisPlacement string   `json:"axis_placement,omitempty"` // auto|left|right|hidden
	SpanNulls     bool     `json:"span_nulls,omitempty"`
	DrawStyle     string   `json:"draw_style,omitempty"` // line|bars|points
}

// DashPanel 是一个面板。
type DashPanel struct {
	ID         int              `json:"id"`
	Title      string           `json:"title"`
	Type       string           `json:"type"`                 // timeseries|stat|gauge|…|candlestick|radar|sankey|…
	DataSource string           `json:"datasource,omitempty"` // 面板级数据源 id（覆盖看板默认；""=继承看板默认）
	Targets    []DashTarget     `json:"targets,omitempty"`
	Grid       DashGrid         `json:"grid"`
	Unit       string           `json:"unit,omitempty"` // percent|percentunit|bytes|Bps|s|ms|short|...（Grafana 单位串）
	Min        *float64         `json:"min,omitempty"`  // gauge/bargauge/timeseries Y 量程
	Max        *float64         `json:"max,omitempty"`
	Decimals   int              `json:"decimals,omitempty"`
	Text       string           `json:"text,omitempty"`     // type=text/markdown/news 的正文
	RawType    string           `json:"raw_type,omitempty"` // type=unsupported 时保留原 Grafana 类型
	Options    DashPanelOptions `json:"options,omitempty"`
}

// dashPanelTypes is the canonical allow-list for normalize / AI / editor.
var dashPanelTypes = map[string]bool{
	"timeseries": true, "stat": true, "gauge": true, "bargauge": true,
	"table": true, "text": true, "markdown": true, "logs": true, "unsupported": true,
	"piechart": true, "pie": true, "barchart": true, "bar": true,
	"histogram": true, "state-timeline": true, "statetimeline": true,
	"heatmap": true, "alertlist": true,
	"candlestick": true, "radar": true,
	"sankey": true, "nodegraph": true, "geomap": true, "flamegraph": true,
	"clock": true, "news": true,
}

// dashNoTargetTypes may omit PromQL/SQL targets.
var dashNoTargetTypes = map[string]bool{
	"text": true, "markdown": true, "alertlist": true, "unsupported": true,
	"clock": true, "news": true,
}

// dashComingSoonTypes render a friendly placeholder card (query preserved for future).
var dashComingSoonTypes = map[string]bool{
	"nodegraph": true, "geomap": true, "flamegraph": true, "news": true,
}

// DashTarget 是面板的一条查询目标。
type DashTarget struct {
	Expr   string `json:"expr"`
	Legend string `json:"legend,omitempty"` // 图例格式，支持 {{label}}
	RefID  string `json:"ref_id,omitempty"`
}

// DashGrid 是 24 栏网格坐标（同 Grafana）。
type DashGrid struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

// ---- ConfigStore CRUD（无密钥字段，机制同 PromRules） ----

// Dashboards 返回全部看板的**元素级副本**：切片本身是新的，但每个看板内部的 Tags/Vars/
// Panels 仍与存储共享底层数组——调用方只能读（列表、元信息），不得原地修改。需要修改
// 某个看板时请用 DashboardByID（深拷贝）。存储侧所有写路径都是「整体替换」而非原地改，
// 因此这里共享的嵌套数据在发布后永远不会再被改写，save() 在锁外序列化也安全。
func (cs *ConfigStore) Dashboards() []Dashboard {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	out := make([]Dashboard, len(cs.cfg.Dashboards))
	copy(out, cs.cfg.Dashboards)
	return out
}

// DashboardByID 返回看板的**深拷贝**。
//
// 此前返回的是浅拷贝：Panels/Targets/Vars/Options 仍指向 cs.cfg.Dashboards 里的底层数组，
// 于是 GET 时的 healImportedDashboard（改网格、改查询、原地排序/重排面板）实际是在**无锁**
// 地改写存储里的那份配置——两个并发 GET 同时 sort 同一数组可以把 [A,B,C] 交换成 [B,C,B]
// （丢一个、重一个），随后任意一次无关的 save() 把它落盘，revision 也不变。
func (cs *ConfigStore) DashboardByID(id string) (Dashboard, bool) {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	for i := range cs.cfg.Dashboards {
		if cs.cfg.Dashboards[i].ID == id {
			return cloneDashboard(cs.cfg.Dashboards[i]), true
		}
	}
	return Dashboard{}, false
}

func cloneStrings(in []string) []string {
	if in == nil {
		return nil
	}
	return append(make([]string, 0, len(in)), in...)
}

func cloneFloatPtr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// cloneDashboard 深拷贝一个看板：所有可达的切片与指针都重新分配，nil 与空切片的区别保持不变
// （Panels 无 omitempty，nil 序列化为 null、空切片为 []）。
func cloneDashboard(d Dashboard) Dashboard {
	out := d
	out.Tags = cloneStrings(d.Tags)
	if d.Vars != nil {
		out.Vars = make([]DashVar, len(d.Vars))
		for i, v := range d.Vars {
			v.Options = cloneStrings(v.Options)
			out.Vars[i] = v
		}
	}
	if d.Panels != nil {
		out.Panels = make([]DashPanel, len(d.Panels))
		for i := range d.Panels {
			out.Panels[i] = cloneDashPanel(d.Panels[i])
		}
	}
	return out
}

func cloneDashPanel(p DashPanel) DashPanel {
	out := p
	if p.Targets != nil {
		out.Targets = append(make([]DashTarget, 0, len(p.Targets)), p.Targets...)
	}
	out.Min = cloneFloatPtr(p.Min)
	out.Max = cloneFloatPtr(p.Max)
	out.Options = cloneDashPanelOptions(p.Options)
	return out
}

func cloneDashPanelOptions(o DashPanelOptions) DashPanelOptions {
	out := o
	out.Decimals = cloneIntPtr(o.Decimals)
	out.Colors = cloneStrings(o.Colors)
	if o.Thresholds != nil {
		out.Thresholds = append(make([]DashThreshold, 0, len(o.Thresholds)), o.Thresholds...)
	}
	if o.Mappings != nil {
		out.Mappings = make([]DashValueMapping, len(o.Mappings))
		for i, m := range o.Mappings {
			m.From = cloneFloatPtr(m.From)
			m.To = cloneFloatPtr(m.To)
			out.Mappings[i] = m
		}
	}
	if o.Overrides != nil {
		out.Overrides = make([]DashFieldOverride, len(o.Overrides))
		for i, ov := range o.Overrides {
			ov.Decimals = cloneIntPtr(ov.Decimals)
			ov.Min = cloneFloatPtr(ov.Min)
			ov.Max = cloneFloatPtr(ov.Max)
			ov.Options = cloneDashPanelOptions(ov.Options)
			out.Overrides[i] = ov
		}
	}
	out.LineWidth = cloneFloatPtr(o.LineWidth)
	out.FillOpacity = cloneFloatPtr(o.FillOpacity)
	out.PointSize = cloneFloatPtr(o.PointSize)
	return out
}

func (cs *ConfigStore) UpsertDashboard(d Dashboard) (Dashboard, error) {
	return cs.UpsertDashboardIfRevision(d, -1)
}

// errDashboardGone 表示带 revision 的更新请求所针对的看板已不存在（期间被删除）。
var errDashboardGone = errors.New("仪表盘不存在（可能已被删除），请刷新后另存为新看板")

// UpsertDashboardIfRevision 在写锁内做乐观锁：expected>=0 时要求当前 revision 匹配，
// expected<0 表示不校验（兼容旧调用）。revision==0 的历史看板也参与比较（视为 0）。
//
// expected>=0 且看板已不存在时返回 errDashboardGone，而不是悄悄以 revision 1 重新创建：
// 否则 A 打开看板、B 删除、A 点保存，B 的删除就被无声撤销（外观资产目录也已随删除清掉，
// 复活的看板 Logo/背景全是死链）。expected<0 的旧调用仍保留「按 ID 创建」语义。
//
// 写入采用写时复制：不原地改写 cs.cfg.Dashboards 的底层数组。save() 在 RLock 下只浅拷贝
// 配置后就释放锁去序列化，原地覆盖/压缩元素会与正在进行的 json.Marshal 数据竞争。
func (cs *ConfigStore) UpsertDashboardIfRevision(d Dashboard, expected int64) (Dashboard, error) {
	if err := normalizeDashboard(&d); err != nil {
		return Dashboard{}, err
	}
	cs.mu.Lock()
	now := time.Now().Unix()
	d.UpdatedAt = now
	cur := cs.cfg.Dashboards
	if d.ID == "" {
		d.ID = genToken()[:8]
		d.Revision = 1
		d.CreatedAt = now
		next := make([]Dashboard, len(cur), len(cur)+1)
		copy(next, cur)
		cs.cfg.Dashboards = append(next, cloneDashboard(d))
	} else {
		idx := -1
		for i := range cur {
			if cur[i].ID == d.ID {
				idx = i
				break
			}
		}
		switch {
		case idx >= 0:
			curRev := cur[idx].Revision
			if expected >= 0 && curRev != expected {
				cs.mu.Unlock()
				return Dashboard{}, fmt.Errorf("revision conflict: current=%d expected=%d", curRev, expected)
			}
			d.CreatedAt = cur[idx].CreatedAt
			d.Revision = curRev + 1
			if d.Revision < 1 {
				d.Revision = 1
			}
			next := make([]Dashboard, len(cur))
			copy(next, cur)
			next[idx] = cloneDashboard(d)
			cs.cfg.Dashboards = next
		case expected >= 0:
			cs.mu.Unlock()
			return Dashboard{}, errDashboardGone
		default:
			d.Revision = 1
			d.CreatedAt = now
			next := make([]Dashboard, len(cur), len(cur)+1)
			copy(next, cur)
			cs.cfg.Dashboards = append(next, cloneDashboard(d))
		}
	}
	cs.mu.Unlock()
	return d, cs.save()
}

// errDashboardRevisionConflict reports optimistic-lock failures from UpsertDashboardIfRevision.
func errDashboardRevisionConflict(err error) bool {
	return err != nil && strings.Contains(err.Error(), "revision conflict:")
}

const (
	// Grafana「Node Exporter Full」(id=1860) 展开后约 120–140 面板；留足余量容纳大型社区模板。
	maxDashboardPanels  = 500
	maxDashboardTargets = 16
	maxDashboardVars    = 64
	maxDashboardText    = 64 << 10
	maxDashboardExpr    = 16 << 10
)

var (
	dashVarNameValid   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
	dashColorValid     = regexp.MustCompile(`(?i)^#([0-9a-f]{3}|[0-9a-f]{6}|[0-9a-f]{8})$|^rgba?\(\s*\d{1,3}\s*,\s*\d{1,3}\s*,\s*\d{1,3}(?:\s*,\s*(?:0|1|0?\.\d+))?\s*\)$`)
	dashAssetURLValid  = regexp.MustCompile(`^/api/v1/dashboards/assets/[A-Za-z0-9_-]{1,64}/[A-Za-z0-9._-]{1,128}$`)
	dashAssetNameValid = regexp.MustCompile(`^[a-f0-9]{8,32}\.(png|jpe?g|webp|svg)$`)
	dashAssetDashIDRe  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// normalizeDashAppearance 校验并规整看板外观字段。
func normalizeDashAppearance(a *DashAppearance) error {
	if a == nil {
		return nil
	}
	a.LogoURL = strings.TrimSpace(a.LogoURL)
	a.BackgroundURL = strings.TrimSpace(a.BackgroundURL)
	a.BackgroundColor = strings.TrimSpace(a.BackgroundColor)
	a.BackgroundFit = strings.ToLower(strings.TrimSpace(a.BackgroundFit))
	if a.LogoURL != "" && !dashAssetURLValid.MatchString(a.LogoURL) {
		return fmt.Errorf("Logo 地址无效：仅支持本站看板资产路径")
	}
	if a.BackgroundURL != "" && !dashAssetURLValid.MatchString(a.BackgroundURL) {
		return fmt.Errorf("背景图地址无效：仅支持本站看板资产路径")
	}
	if a.BackgroundColor != "" {
		if len(a.BackgroundColor) > 64 || !dashColorValid.MatchString(a.BackgroundColor) {
			return fmt.Errorf("背景色格式无效：请使用 #RGB / #RRGGBB / #RRGGBBAA 或 rgb()/rgba()")
		}
	}
	switch a.BackgroundFit {
	case "", "cover", "contain", "repeat":
		if a.BackgroundFit == "" && a.BackgroundURL != "" {
			a.BackgroundFit = "cover"
		}
	default:
		return fmt.Errorf("背景图适配方式无效：仅支持 cover / contain / repeat")
	}
	if a.PanelOpacity != 0 {
		if a.PanelOpacity < 0.55 || a.PanelOpacity > 1 {
			return fmt.Errorf("面板不透明度须在 0.55–1 之间")
		}
		// 保留两位小数，避免浮点噪声
		a.PanelOpacity = math.Round(a.PanelOpacity*100) / 100
	}
	return nil
}

// normalizeDashboard 是所有手工编辑、导入和 AI 生成看板共同经过的信任边界。
// 它既限制载荷/查询规模，也把网格与标识规整到前端可安全渲染的范围。
func normalizeDashboard(d *Dashboard) error {
	if d == nil {
		return fmt.Errorf("仪表盘不能为空")
	}
	d.Name = strings.TrimSpace(d.Name)
	if d.Name == "" {
		return fmt.Errorf("仪表盘名称不能为空")
	}
	if len([]rune(d.Name)) > 120 {
		return fmt.Errorf("仪表盘名称不能超过 120 个字符")
	}
	d.Description = strings.TrimSpace(d.Description)
	if len([]rune(d.Description)) > 2000 {
		return fmt.Errorf("仪表盘描述不能超过 2000 个字符")
	}
	if err := normalizeDashAppearance(&d.Appearance); err != nil {
		return err
	}
	if len(d.Tags) > 20 {
		return fmt.Errorf("仪表盘标签不能超过 20 个")
	}
	tagSeen := map[string]bool{}
	tags := d.Tags[:0]
	for _, tag := range d.Tags {
		tag = strings.TrimSpace(tag)
		if tag == "" || tagSeen[tag] {
			continue
		}
		if len([]rune(tag)) > 40 {
			return fmt.Errorf("仪表盘标签不能超过 40 个字符")
		}
		tagSeen[tag] = true
		tags = append(tags, tag)
	}
	d.Tags = tags
	if len(d.DataSource) > 128 || len(d.Source) > 256 {
		return fmt.Errorf("仪表盘数据源或来源字段过长")
	}
	if len(d.Vars) > maxDashboardVars {
		return fmt.Errorf("模板变量不能超过 %d 个", maxDashboardVars)
	}
	varSeen := map[string]bool{}
	for i := range d.Vars {
		v := &d.Vars[i]
		v.Name = strings.TrimSpace(v.Name)
		if !dashVarNameValid.MatchString(v.Name) {
			return fmt.Errorf("模板变量名 %q 无效：仅支持英文、数字和下划线，且不能以数字开头", v.Name)
		}
		if varSeen[v.Name] {
			return fmt.Errorf("模板变量名 %q 重复", v.Name)
		}
		varSeen[v.Name] = true
		switch v.Type {
		case "query", "custom", "constant", "textbox":
		default:
			return fmt.Errorf("模板变量 %q 的类型无效", v.Name)
		}
		if len(v.Query) > maxDashboardExpr || len(v.Current) > 4096 || len([]rune(v.Label)) > 80 {
			return fmt.Errorf("模板变量 %q 的内容过长", v.Name)
		}
		if len(v.Options) > 500 {
			return fmt.Errorf("模板变量 %q 的候选值不能超过 500 个", v.Name)
		}
		for _, option := range v.Options {
			if len(option) > 4096 {
				return fmt.Errorf("模板变量 %q 的候选值过长", v.Name)
			}
		}
	}
	if d.Panels == nil {
		d.Panels = []DashPanel{}
	}
	if len(d.Panels) > maxDashboardPanels {
		return fmt.Errorf("面板数量为 %d，超过上限 %d（大型 Grafana 模板请拆分导入，或联系管理员调高上限）",
			len(d.Panels), maxDashboardPanels)
	}
	panelIDs := map[int]bool{}
	nextID := 1
	for _, p := range d.Panels {
		if p.ID >= nextID {
			nextID = p.ID + 1
		}
	}
	for i := range d.Panels {
		p := &d.Panels[i]
		if p.Type == "markdown" {
			p.Type = "text" // markdown is an alias of text
		}
		if p.Type == "statetimeline" {
			p.Type = "state-timeline"
		}
		if p.Type == "pie" {
			p.Type = "piechart"
		}
		if p.Type == "bar" {
			p.Type = "barchart"
		}
		if !dashPanelTypes[p.Type] {
			// Preserve unknown types as unsupported placeholders (Grafana / AI edge cases).
			if p.RawType == "" {
				p.RawType = p.Type
			}
			p.Type = "unsupported"
		}
		if p.ID <= 0 || panelIDs[p.ID] {
			for panelIDs[nextID] {
				nextID++
			}
			p.ID = nextID
			nextID++
		}
		panelIDs[p.ID] = true
		p.Title = strings.TrimSpace(p.Title)
		if len([]rune(p.Title)) > 160 {
			return fmt.Errorf("面板标题不能超过 160 个字符")
		}
		if len(p.DataSource) > 128 || len(p.Unit) > 64 || len(p.RawType) > 128 {
			return fmt.Errorf("面板 %q 的配置字段过长", p.Title)
		}
		if len(p.Text) > maxDashboardText {
			return fmt.Errorf("文本面板 %q 不能超过 64 KiB", p.Title)
		}
		if len(p.Targets) > maxDashboardTargets {
			return fmt.Errorf("面板 %q 的查询不能超过 %d 条", p.Title, maxDashboardTargets)
		}
		for j := range p.Targets {
			t := &p.Targets[j]
			t.Expr = strings.TrimSpace(t.Expr)
			t.Legend = strings.TrimSpace(t.Legend)
			if len(t.Expr) > maxDashboardExpr {
				return fmt.Errorf("面板 %q 的查询表达式不能超过 16 KiB", p.Title)
			}
			if len([]rune(t.Legend)) > 256 || len(t.RefID) > 32 {
				return fmt.Errorf("面板 %q 的图例或引用 ID 过长", p.Title)
			}
		}
		if !dashNoTargetTypes[p.Type] && !dashComingSoonTypes[p.Type] && len(p.Targets) == 0 {
			return fmt.Errorf("面板 %q 至少需要一条查询", p.Title)
		}
		p.Grid.X = max(0, min(23, p.Grid.X))
		p.Grid.Y = max(0, min(10000, p.Grid.Y))
		p.Grid.W = max(1, min(24, p.Grid.W))
		if p.Grid.X+p.Grid.W > 24 {
			p.Grid.X = 24 - p.Grid.W
		}
		p.Grid.H = max(1, min(48, p.Grid.H))
		if p.Min != nil && (math.IsNaN(*p.Min) || math.IsInf(*p.Min, 0)) {
			return fmt.Errorf("面板 %q 的最小值无效", p.Title)
		}
		if p.Max != nil && (math.IsNaN(*p.Max) || math.IsInf(*p.Max, 0)) {
			return fmt.Errorf("面板 %q 的最大值无效", p.Title)
		}
		if p.Min != nil && p.Max != nil && *p.Min >= *p.Max {
			return fmt.Errorf("面板 %q 的最小值必须小于最大值", p.Title)
		}
		if p.Decimals < 0 {
			p.Decimals = 0
		}
		if p.Decimals > 10 {
			p.Decimals = 10
		}
		if err := normalizeDashPanelOptions(&p.Options, p.Title); err != nil {
			return err
		}
	}
	return nil
}

func normalizeDashPanelOptions(o *DashPanelOptions, title string) error {
	if o == nil {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(o.Sort)) {
	case "", "desc", "asc", "none":
		o.Sort = strings.ToLower(strings.TrimSpace(o.Sort))
	default:
		return fmt.Errorf("面板 %q 的排序选项无效（desc|asc|none）", title)
	}
	if o.Limit < 0 {
		o.Limit = 0
	}
	if o.Limit > 200 {
		o.Limit = 200
	}
	if o.Decimals != nil {
		if *o.Decimals < 0 {
			z := 0
			o.Decimals = &z
		}
		if *o.Decimals > 10 {
			t := 10
			o.Decimals = &t
		}
	}
	switch strings.ToLower(strings.TrimSpace(o.Palette)) {
	case "", "classic", "warm", "cool", "traffic", "mono", "custom":
		o.Palette = strings.ToLower(strings.TrimSpace(o.Palette))
	default:
		// Soft-clear unknown LLM/Grafana palette names so AI apply isn't blocked.
		o.Palette = ""
	}
	if len(o.Colors) > 32 {
		o.Colors = o.Colors[:32]
	}
	clean := o.Colors[:0]
	for _, c := range o.Colors {
		c = strings.TrimSpace(c)
		if isDashHexColor(c) {
			clean = append(clean, c)
		}
	}
	o.Colors = clean
	switch strings.ToLower(strings.TrimSpace(o.Legend)) {
	case "", "top", "bottom", "right", "hidden":
		o.Legend = strings.ToLower(strings.TrimSpace(o.Legend))
	case "list", "table", "show": // Grafana displayMode leftovers
		o.Legend = "bottom"
	default:
		o.Legend = ""
	}
	switch strings.ToLower(strings.TrimSpace(o.ChartStyle)) {
	case "", "line", "area", "bar":
		o.ChartStyle = strings.ToLower(strings.TrimSpace(o.ChartStyle))
	default:
		o.ChartStyle = ""
	}
	switch strings.ToLower(strings.TrimSpace(o.ThresholdMode)) {
	case "", "absolute", "percentage":
		o.ThresholdMode = strings.ToLower(strings.TrimSpace(o.ThresholdMode))
	default:
		o.ThresholdMode = "absolute"
	}
	switch strings.ToLower(strings.TrimSpace(o.GradientMode)) {
	case "", "none", "opacity", "hue", "scheme":
		o.GradientMode = strings.ToLower(strings.TrimSpace(o.GradientMode))
	default:
		o.GradientMode = ""
	}
	switch strings.ToLower(strings.TrimSpace(o.AxisPlacement)) {
	case "", "auto", "left", "right", "hidden":
		o.AxisPlacement = strings.ToLower(strings.TrimSpace(o.AxisPlacement))
	default:
		o.AxisPlacement = ""
	}
	switch strings.ToLower(strings.TrimSpace(o.DrawStyle)) {
	case "", "line", "bars", "points":
		o.DrawStyle = strings.ToLower(strings.TrimSpace(o.DrawStyle))
	default:
		o.DrawStyle = ""
	}
	// Derive chart_style from Grafana drawStyle when unset.
	if o.ChartStyle == "" {
		switch o.DrawStyle {
		case "bars":
			o.ChartStyle = "bar"
		case "line":
			if o.FillOpacity != nil && *o.FillOpacity > 0 {
				o.ChartStyle = "area"
			} else {
				o.ChartStyle = "line"
			}
		}
	}
	if o.LineWidth != nil {
		if *o.LineWidth < 0 {
			z := 0.0
			o.LineWidth = &z
		}
		if *o.LineWidth > 10 {
			z := 10.0
			o.LineWidth = &z
		}
	}
	if o.FillOpacity != nil {
		if *o.FillOpacity < 0 {
			z := 0.0
			o.FillOpacity = &z
		}
		if *o.FillOpacity > 100 {
			z := 100.0
			o.FillOpacity = &z
		}
	}
	if o.PointSize != nil {
		if *o.PointSize < 0 {
			z := 0.0
			o.PointSize = &z
		}
		if *o.PointSize > 40 {
			z := 40.0
			o.PointSize = &z
		}
	}
	if len(o.NoValue) > 64 {
		o.NoValue = o.NoValue[:64]
	}
	if len(o.ColorMode) > 64 {
		o.ColorMode = o.ColorMode[:64]
	}
	o.Mappings = normalizeDashMappings(o.Mappings)
	if len(o.Overrides) > 32 {
		o.Overrides = o.Overrides[:32]
	}
	for i := range o.Overrides {
		ov := &o.Overrides[i]
		ov.MatcherID = strings.TrimSpace(ov.MatcherID)
		if len(ov.MatcherID) > 64 {
			ov.MatcherID = ov.MatcherID[:64]
		}
		ov.MatcherOptions = strings.TrimSpace(ov.MatcherOptions)
		if len(ov.MatcherOptions) > 256 {
			ov.MatcherOptions = ov.MatcherOptions[:256]
		}
		ov.Unit = strings.TrimSpace(ov.Unit)
		if len(ov.Unit) > 64 {
			ov.Unit = ov.Unit[:64]
		}
		if len(ov.NoValue) > 64 {
			ov.NoValue = ov.NoValue[:64]
		}
		// Nested overrides are not supported; strip to avoid recursive normalize.
		ov.Options.Overrides = nil
		if err := normalizeDashPanelOptions(&ov.Options, title+" override"); err != nil {
			return err
		}
	}
	if len(o.Thresholds) > 16 {
		o.Thresholds = o.Thresholds[:16]
	}
	th := o.Thresholds[:0]
	for _, t := range o.Thresholds {
		if math.IsNaN(t.Value) || math.IsInf(t.Value, 0) {
			continue
		}
		c := strings.TrimSpace(t.Color)
		if !isDashHexColor(c) && !isDashCSSColorToken(c) {
			continue
		}
		th = append(th, DashThreshold{Value: t.Value, Color: c})
	}
	sort.SliceStable(th, func(i, j int) bool { return th[i].Value < th[j].Value })
	o.Thresholds = th
	return nil
}

func normalizeDashMappings(in []DashValueMapping) []DashValueMapping {
	if len(in) > 64 {
		in = in[:64]
	}
	out := in[:0]
	for _, m := range in {
		typ := strings.ToLower(strings.TrimSpace(m.Type))
		switch typ {
		case "value", "range", "regex", "special", "valuetext":
			if typ == "valuetext" {
				typ = "value"
			}
		default:
			continue
		}
		m.Type = typ
		m.Value = strings.TrimSpace(m.Value)
		m.Pattern = strings.TrimSpace(m.Pattern)
		m.Special = strings.TrimSpace(m.Special)
		m.Text = strings.TrimSpace(m.Text)
		if len(m.Text) > 128 {
			m.Text = m.Text[:128]
		}
		c := strings.TrimSpace(m.Color)
		if c != "" && !isDashHexColor(c) && !isDashCSSColorToken(c) {
			c = ""
		}
		m.Color = c
		if typ == "range" {
			if m.From != nil && (math.IsNaN(*m.From) || math.IsInf(*m.From, 0)) {
				m.From = nil
			}
			if m.To != nil && (math.IsNaN(*m.To) || math.IsInf(*m.To, 0)) {
				m.To = nil
			}
		}
		out = append(out, m)
	}
	return out
}

func isDashHexColor(c string) bool {
	if len(c) != 4 && len(c) != 7 && len(c) != 9 {
		return false
	}
	if c[0] != '#' {
		return false
	}
	for i := 1; i < len(c); i++ {
		ch := c[i]
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') && (ch < 'A' || ch > 'F') {
			return false
		}
	}
	return true
}

func isDashCSSColorToken(c string) bool {
	switch strings.ToLower(c) {
	case "var(--ok)", "var(--warn)", "var(--crit)", "var(--accent)", "var(--txt)", "var(--muted)":
		return true
	}
	return false
}

// DeleteDashboard 删除看板。新建切片而非 cs.cfg.Dashboards[:0] 原地压缩：后者会移动
// 正被另一个 save() 在锁外序列化的同一底层数组（见 UpsertDashboardIfRevision）。
func (cs *ConfigStore) DeleteDashboard(id string) error {
	cs.mu.Lock()
	kept := make([]Dashboard, 0, len(cs.cfg.Dashboards))
	for _, d := range cs.cfg.Dashboards {
		if d.ID != id {
			kept = append(kept, d)
		}
	}
	cs.cfg.Dashboards = kept
	cs.mu.Unlock()
	return cs.save()
}

// ---- 模板变量替换 ----

var dashVarRe = regexp.MustCompile(`\$(?:\{(\w+)\}|(\w+))`)

// normalizeDashQueryVars 把前端传来的变量值规范成可安全替换的 PromQL 片段：
// 「全部」/$__all/空 → .* ；逗号多值 → a|b。
func normalizeDashQueryVars(vars map[string]string) map[string]string {
	if len(vars) == 0 {
		return vars
	}
	out := make(map[string]string, len(vars))
	for k, v := range vars {
		v = strings.TrimSpace(v)
		switch {
		case v == "" || v == "$__all" || v == "All" || v == ".*":
			out[k] = ".*"
		case strings.Contains(v, ","):
			parts := strings.Split(v, ",")
			for i := range parts {
				parts[i] = strings.TrimSpace(parts[i])
			}
			out[k] = strings.Join(parts, "|")
		default:
			out[k] = v
		}
	}
	return out
}

// promoteLabelEqToRegex 把 label="a|b" / label=".*" 提升为 label=~"..."，
// 否则「全部」替换成 .* 后仍用 = 会匹配不到任何序列。
var labelEqNeedsRegex = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)="([^"]*(?:\||\.\*)[^"]*)"`)

func promoteLabelEqToRegex(expr string) string {
	if expr == "" || (!strings.Contains(expr, "|") && !strings.Contains(expr, ".*")) {
		return expr
	}
	return labelEqNeedsRegex.ReplaceAllString(expr, `${1}=~"${2}"`)
}

// substituteVars 把表达式里的 $var / ${var} 替换为选中值，并处理 $__interval / $__range 内建量。
// vars 是「变量名 → 值」。多值 / 全选会规范为正则并自动把 = 提升为 =~。
func substituteVars(expr string, vars map[string]string, stepSec, rangeSec int64) string {
	if expr == "" {
		return expr
	}
	vars = normalizeDashQueryVars(vars)
	out := dashVarRe.ReplaceAllStringFunc(expr, func(m string) string {
		sub := dashVarRe.FindStringSubmatch(m)
		name := sub[1]
		if name == "" {
			name = sub[2]
		}
		switch name {
		case "__interval", "__rate_interval":
			return durLabel(stepSec)
		case "__range", "__range_s":
			return durLabel(rangeSec)
		case "__interval_ms":
			return strconv.FormatInt(stepSec*1000, 10)
		}
		if v, ok := vars[name]; ok {
			return v
		}
		return m // 未知变量原样保留（避免破坏含 $ 的合法表达式）
	})
	return promoteLabelEqToRegex(out)
}

// sqlVarRefRe 匹配 SQL 里的 $var / ${var}，并连同紧邻的一对引号（'$v' / "$v"）一起捕获，
// 以便多值时整体展开成带引号的列表。
var sqlVarRefRe = regexp.MustCompile(`(['"]?)\$(?:\{([A-Za-z_][A-Za-z0-9_]*)\}|([A-Za-z_][A-Za-z0-9_]*))(['"]?)`)

// sqlQuoteLiteral 用引号 q 包裹 v，并按 SQL 规则把内部的 q 加倍；backslash=true（MySQL 默认
// sql_mode）时反斜杠同样转义，避免值末尾的 \ 吞掉闭合引号。
func sqlQuoteLiteral(v, q string, backslash bool) string {
	if backslash {
		v = strings.ReplaceAll(v, `\`, `\\`)
	}
	return q + strings.ReplaceAll(v, q, q+q) + q
}

// substituteSQLVars 为 SQL 面板替换模板变量。与 substituteVars 不同，它**不**套用 PromQL 语义
// （「全部」→ .*、多值 → a|b、label= → =~）——那些改写放进 SQL 里，要么静默查不到行
// （env = '.*'），要么直接语法错误（env=~"a|b"、IN (a|b)）：
//   - 单值：带引号引用（'$env' / "$env"）按该引号转义；裸引用原样替换（数值、标识符）；
//   - 多值（逗号分隔）：展开成逐项转义的带引号列表 'a','b'（带引号引用沿用原引号），可直接
//     用于 IN ($env) / IN ('$env')；
//   - 「全部」/空值：替换为空串（带引号即 ”），SQL 中可写 ('$env' = ” OR env = '$env')；
//   - $__interval / $__range 等内建量与 PromQL 面板一致。
//
// 注意：这里只为「查询结果正确」负责；SQL 文本本身由客户端提交，安全边界是只读执行闸门
// （pgQueryReadOnly / mysqlQueryReadOnly），而不是变量转义。
func substituteSQLVars(sqlText string, vars map[string]string, stepSec, rangeSec int64, backslashEscapes bool) string {
	if sqlText == "" || !strings.Contains(sqlText, "$") {
		return sqlText
	}
	return sqlVarRefRe.ReplaceAllStringFunc(sqlText, func(m string) string {
		sub := sqlVarRefRe.FindStringSubmatch(m)
		lq, name, rq := sub[1], sub[2], sub[4]
		if name == "" {
			name = sub[3]
		}
		quoted := lq != "" && lq == rq
		switch name {
		case "__interval", "__rate_interval":
			return lq + durLabel(stepSec) + rq
		case "__range", "__range_s":
			return lq + durLabel(rangeSec) + rq
		case "__interval_ms":
			return lq + strconv.FormatInt(stepSec*1000, 10) + rq
		}
		raw, ok := vars[name]
		if !ok {
			return m // 未知变量原样保留（如 PostgreSQL 的 $1 位置参数、$tag$ 定界串）
		}
		v := strings.TrimSpace(raw)
		if v == "" || v == "$__all" || v == "All" || v == ".*" {
			return lq + rq
		}
		var parts []string
		if strings.Contains(v, ",") {
			for _, part := range strings.Split(v, ",") {
				if part = strings.TrimSpace(part); part != "" {
					parts = append(parts, part)
				}
			}
		}
		if len(parts) > 1 {
			q := "'"
			if quoted {
				q = lq
			}
			items := make([]string, len(parts))
			for i, part := range parts {
				items[i] = sqlQuoteLiteral(part, q, backslashEscapes)
			}
			if quoted {
				return strings.Join(items, ",")
			}
			return lq + strings.Join(items, ",") + rq
		}
		if len(parts) == 1 {
			v = parts[0]
		}
		if quoted {
			return sqlQuoteLiteral(v, lq, backslashEscapes)
		}
		return lq + v + rq
	})
}

// durLabel 把秒转成 Prometheus 时长串（如 90 → "90s"，600 → "10m"，7200 → "2h"）。
func durLabel(sec int64) string {
	if sec <= 0 {
		sec = 60
	}
	switch {
	case sec%3600 == 0:
		return strconv.FormatInt(sec/3600, 10) + "h"
	case sec%60 == 0:
		return strconv.FormatInt(sec/60, 10) + "m"
	default:
		return strconv.FormatInt(sec, 10) + "s"
	}
}

// resolveVarValues 解析一个模板变量的候选值：custom 直接给候选，query 走 label_values 解析。
// labelValues 注入 VM 标签查询（(label, matchMetric) → 取值集）。
func resolveVarValues(v DashVar, labelValues func(label, match string) ([]string, bool)) []string {
	switch v.Type {
	case "custom":
		return v.Options
	case "constant", "textbox":
		if v.Current != "" {
			return []string{v.Current}
		}
		return nil
	case "query":
		if labelValues == nil {
			return nil
		}
		metric, label, ok := parseLabelValues(v.Query)
		if !ok {
			return nil
		}
		vals, _ := labelValues(label, metric)
		return vals
	}
	return nil
}

var labelValuesRe = regexp.MustCompile(`^\s*label_values\s*\(\s*(?:(.+?)\s*,\s*)?([a-zA-Z_][a-zA-Z0-9_]*)\s*\)\s*$`)

// parseLabelValues 解析 Grafana 的 label_values(metric, label) 或 label_values(label)。
// 返回 (matchSelector, label, ok)。metric 为空表示对全部序列取该标签值。
func parseLabelValues(q string) (metric, label string, ok bool) {
	m := labelValuesRe.FindStringSubmatch(strings.TrimSpace(q))
	if m == nil {
		return "", "", false
	}
	metric = strings.TrimSpace(m[1])
	label = strings.TrimSpace(m[2])
	// metric 可能是裸指标名（node_up）或选择器（node_up{job="x"}）；裸名转成选择器供 match[] 用。
	if metric != "" && !strings.Contains(metric, "{") && isBareMetric(metric) {
		metric = metric + `{}`
	}
	return metric, label, label != ""
}

func isBareMetric(s string) bool {
	for _, r := range s {
		if !(r == '_' || r == ':' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
			return false
		}
	}
	return s != ""
}

// dashVarMap 把变量的当前值汇成替换用的 map；多值/全选组成 PromQL 正则替换体。
func dashVarMap(vars []DashVar) map[string]string {
	out := make(map[string]string, len(vars))
	for _, v := range vars {
		val := v.Current
		if v.IncludeAll && (val == "" || val == "$__all" || val == "All") {
			val = ".*" // 全选 → 正则通配（配合 =~ 使用）
		}
		// 逗号分隔的多值 → a|b|c
		if strings.Contains(val, ",") {
			parts := strings.Split(val, ",")
			for i := range parts {
				parts[i] = strings.TrimSpace(parts[i])
			}
			val = strings.Join(parts, "|")
		}
		out[v.Name] = val
	}
	return out
}

// sortPanels 按 gridPos (y, x) 排序，保证网格渲染顺序与 Grafana 一致。
func sortPanels(panels []DashPanel) {
	sort.SliceStable(panels, func(i, j int) bool {
		if panels[i].Grid.Y != panels[j].Grid.Y {
			return panels[i].Grid.Y < panels[j].Grid.Y
		}
		return panels[i].Grid.X < panels[j].Grid.X
	})
}

var (
	grafanaClassicVarRe = regexp.MustCompile(`\[\[([a-zA-Z_][a-zA-Z0-9_]*)\]\]`)
	// label="$name" 或 label="${name}"（允许标签与 = 之间空白）。变量名在替换回调里按集合判定，
	// 整式只扫一遍——此前对每个变量各编译一个正则，500 面板×16 查询×64 变量的看板每次 GET
	// 要编译五十余万次（约 16 秒 CPU）。
	templateVarEqRe = regexp.MustCompile(`\b([a-zA-Z_][a-zA-Z0-9_]*)\s*=\s*"(\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*))"`)
	// SQL 识别：SELECT/SHOW/EXPLAIN/DESC…，以及 `WITH name AS (` 形式的 CTE（MetricsQL 的
	// `WITH (x = …)` 模板语法以括号开头，不会被误判）。
	sqlQueryLeadRe = regexp.MustCompile("(?is)^\\s*(?:(?:select|show|explain|describe|desc|values)\\b|with\\s+(?:recursive\\s+)?[A-Za-z_\"`])")
)

// defaultTemplateVarNames 是看板未声明变量时，promoteTemplateVarEq 默认提升的常见变量名。
var defaultTemplateVarNames = []string{"instance", "host", "job", "node", "ident", "category", "device", "ifname"}

// expandGrafanaClassicVars 把 Grafana 旧式 [[var]] 写成 $var，便于后续统一替换与 =~ 提升。
func expandGrafanaClassicVars(expr string) string {
	if expr == "" || !strings.Contains(expr, "[[") {
		return expr
	}
	return grafanaClassicVarRe.ReplaceAllString(expr, `$$$1`)
}

// looksLikeSQLQuery 粗判表达式是否为 SQL（SQL 面板绝不能套用 PromQL 的 =~ 提升 / 指标纠偏）。
func looksLikeSQLQuery(expr string) bool {
	return expr != "" && sqlQueryLeadRe.MatchString(expr)
}

// promoteTemplateVarEq 把 label="$var" / label="${var}" 提升为 =~。
// 「全部」时服务端会把变量换成 .*，若仍用 = 则永远匹配不到序列——这是 Grafana 导入看板空图的首要原因。
func promoteTemplateVarEq(expr string, varNames []string) string {
	if expr == "" || !strings.Contains(expr, "$") {
		return expr
	}
	names := varNames
	if len(names) == 0 {
		names = defaultTemplateVarNames
	}
	set := make(map[string]bool, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" || strings.HasPrefix(name, "__") {
			continue
		}
		set[name] = true
	}
	if len(set) == 0 {
		return expr
	}
	return templateVarEqRe.ReplaceAllStringFunc(expr, func(m string) string {
		sub := templateVarEqRe.FindStringSubmatch(m)
		name := sub[3]
		if name == "" {
			name = sub[4]
		}
		if !set[name] {
			return m
		}
		return sub[1] + `=~"` + sub[2] + `"`
	})
}

func dashGridOverlap(a, b DashGrid) bool {
	if a.W <= 0 || a.H <= 0 || b.W <= 0 || b.H <= 0 {
		return false
	}
	return a.X < b.X+b.W && a.X+a.W > b.X && a.Y < b.Y+b.H && a.Y+a.H > b.Y
}

func panelsGridOverlap(panels []DashPanel) bool {
	for i := 0; i < len(panels); i++ {
		for j := i + 1; j < len(panels); j++ {
			if dashGridOverlap(panels[i].Grid, panels[j].Grid) {
				return true
			}
		}
	}
	return false
}

// resolvePanelOverlaps 在尽量保留原 x/w/h 的前提下，把重叠面板下推，修复 Grafana 折叠行展平或
// 短面板被前端抬高 h 后留下的叠层（表现为中间一排「挤成细条」）。
func resolvePanelOverlaps(panels []DashPanel) {
	sortPanels(panels)
	for i := range panels {
		for {
			moved := false
			for j := 0; j < i; j++ {
				if !dashGridOverlap(panels[i].Grid, panels[j].Grid) {
					continue
				}
				newY := panels[j].Grid.Y + panels[j].Grid.H
				if panels[i].Grid.Y < newY {
					panels[i].Grid.Y = newY
					moved = true
				}
			}
			if !moved {
				break
			}
		}
	}
}

// compactPanelGrid 消除垂直空洞（Grafana 折叠行展平后常见「断层」）：
// 按 y,x 顺序，把每个面板在保持 x/w/h 的前提下尽量上移到不与上方水平相交面板冲突的最低 y。
// 与 resolvePanelOverlaps 互补：后者只处理重叠下推，本函数关闭非重叠空洞。
func compactPanelGrid(panels []DashPanel) bool {
	if len(panels) == 0 {
		return false
	}
	sortPanels(panels)
	changed := false
	for i := range panels {
		g := &panels[i].Grid
		minY := 0
		for j := 0; j < i; j++ {
			o := panels[j].Grid
			// 水平方向有交集时，必须落在对方底边之下
			if g.X < o.X+o.W && g.X+g.W > o.X {
				if bottom := o.Y + o.H; bottom > minY {
					minY = bottom
				}
			}
		}
		if g.Y != minY {
			g.Y = minY
			changed = true
		}
	}
	return changed
}

var hostLegendRe = regexp.MustCompile(`\{\{\s*host\s*\}\}`)

// dashHealOpts 控制 healDashboard 的改写范围。
type dashHealOpts struct {
	// presentation 允许改写「展示层」：stat/gauge/unsupported 高度钳制、AI 默认阈值阶梯剥离、
	// AI 分区整行重排。只应在导入/生成时，或对**从未被人工保存过**的存量看板打开——否则每次
	// GET 都会把用户亲手调过的高度/布局悄悄改回去，下一次保存还会把改回去的值落盘。
	presentation bool
	// dsType 把面板数据源引用解析为类型（prometheus/vm/loki/postgres/mysql…）；返回 "" 表示
	// 查询时会落到内置 VictoriaMetrics。nil 表示无法解析：此时只有 ""/"vm" 视为内置。
	dsType func(ref string) string
}

// dashPanelEffectiveDS 返回面板实际生效的数据源引用（面板级优先，其次看板级）。
func dashPanelEffectiveDS(d *Dashboard, p *DashPanel) string {
	if ds := strings.TrimSpace(p.DataSource); ds != "" {
		return ds
	}
	return strings.TrimSpace(d.DataSource)
}

// dashRefIsBuiltinVM 判断数据源引用是否落到内置 VictoriaMetrics。只有内置 VM 上才有
// aiops_* 指标、才适合做 node_* → aiops_* 纠偏；外部 Prometheus 可能真有 node_exporter。
func dashRefIsBuiltinVM(ref string, dsType func(string) string) bool {
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.EqualFold(ref, "vm") {
		return true
	}
	if dsType == nil {
		return false
	}
	return dsType(ref) == ""
}

// dashTargetIsSQL 判断查询是否为 SQL（SQL 数据源或明显的 SQL 文本）。
func dashTargetIsSQL(ref, expr string, dsType func(string) string) bool {
	if dsType != nil && strings.TrimSpace(ref) != "" && isSQLDataSourceType(dsType(ref)) {
		return true
	}
	return looksLikeSQLQuery(expr)
}

// dashboardPresentationHealable 报告 GET 时是否还能改写展示层：只针对导入/AI/模板生成后
// **从未被人工保存过**的看板（revision ≤ 1）。手工创建的看板（Source 为空）以及任何
// 人工保存过的看板，用户选定的高度与布局一律原样返回。
func dashboardPresentationHealable(d *Dashboard) bool {
	return d != nil && strings.TrimSpace(d.Source) != "" && d.Revision <= 1
}

// healImportedDashboard 固化导入/生成看板的常见缺陷：=~ 提升、经典变量语法、去掉图例中的
// 主机 ID、网格重叠下推、纵向空洞紧凑、unsupported 占位缩高等（含展示层改写）。
// 返回是否发生了修改。GET 路径请用 healDashboard + dashboardPresentationHealable。
func healImportedDashboard(d *Dashboard) bool {
	return healDashboard(d, dashHealOpts{presentation: true})
}

func healDashboard(d *Dashboard, opts dashHealOpts) bool {
	if d == nil {
		return false
	}
	changed := false
	varNames := make([]string, 0, len(d.Vars))
	for i := range d.Vars {
		v := &d.Vars[i]
		if v.Name != "" {
			varNames = append(varNames, v.Name)
		}
		if v.IncludeAll && (v.Current == "" || v.Current == "All") {
			v.Current = "$__all"
			changed = true
		}
	}
	aiSource := isAIDashboardSource(d.Source)
	for i := range d.Panels {
		p := &d.Panels[i]
		if p.Grid.W <= 0 {
			p.Grid.W = 12
			changed = true
		}
		if p.Grid.H <= 0 {
			p.Grid.H = 8
			changed = true
		}
		if p.Grid.W > 24 {
			p.Grid.W = 24
			changed = true
		}
		if opts.presentation {
			// 不支持的面板仍保留查询信息，但缩成矮条，避免 1860 类看板里大块「空壳」占位造成断层感。
			if p.Type == "unsupported" && p.Grid.H > 3 {
				p.Grid.H = 3
				changed = true
			}
			// KPI/stat：紧凑高度（3~5）。过矮抬到 3；旧 AI/导入的过高 KPI（≥6）压到 4，避免大块空白。
			if p.Type == "stat" && p.Grid.H > 0 {
				if p.Grid.H < 3 {
					p.Grid.H = 3
					changed = true
				} else if p.Grid.H > 5 {
					p.Grid.H = 4
					changed = true
				}
			}
			if p.Type == "gauge" && p.Grid.H > 0 {
				if p.Grid.H < 4 {
					p.Grid.H = 4
					changed = true
				} else if p.Grid.H > 6 {
					p.Grid.H = 5
					changed = true
				}
			}
			// AI 看板：惰性去掉默认 0/75/90 阈值阶梯（用户自定义阶梯保留）。
			if aiSource && isStockAIThresholdLadder(p.Options.Thresholds) {
				p.Options.Thresholds = nil
				p.Options.ThresholdMode = ""
				changed = true
			}
		}
		ref := dashPanelEffectiveDS(d, p)
		builtin := dashRefIsBuiltinVM(ref, opts.dsType)
		for j := range p.Targets {
			expr := p.Targets[j].Expr
			neu := expr
			// SQL 面板：label="$var" → =~ 与 node_* 纠偏都是 PromQL 语义，套到 SQL 上只会改坏查询。
			if !dashTargetIsSQL(ref, expr, opts.dsType) {
				neu = promoteTemplateVarEq(expandGrafanaClassicVars(expr), varNames)
				// AI 看板（仅内置 VM）：惰性把 Grafana node_* 公式纠成平台 aiops_*，修复「大面积空白」存量板。
				// 外部 Prometheus 可能真有 node_exporter，改写反而让面板变空（与 healPanelQueryExpr 同一规则）。
				if aiSource && builtin && p.Type != "logs" {
					neu = healAIDashExprWithTitle(p.Title, neu)
				}
			}
			if neu != expr {
				p.Targets[j].Expr = neu
				changed = true
			}
			// 去掉图例中的 {{host}}（主机 ID），已有 AI 看板打开时惰性修复
			leg := p.Targets[j].Legend
			if hostLegendRe.MatchString(leg) {
				if neuLeg := healAIDashLegend(leg); neuLeg != leg {
					p.Targets[j].Legend = neuLeg
					changed = true
				}
			}
		}
	}
	sortPanels(d.Panels)
	// AI 看板：若存在半行空白、跨区混行或垂直断层，按分区整行重排（与「应用优化」同源布局器）。
	if opts.presentation && aiSource && aiDashLayoutNeedsTidy(d.Panels) {
		layoutAIDashPanels(d.Panels)
		changed = true
	} else {
		if panelsGridOverlap(d.Panels) {
			resolvePanelOverlaps(d.Panels)
			changed = true
		}
		if compactPanelGrid(d.Panels) {
			changed = true
		}
	}
	return changed
}

// checkDashboardImportLimits 在导入映射之后、heal 之前先挡住超出 normalizeDashboard 上限的
// 看板：heal 的代价约为「面板 × 查询 × (变量 + 重叠下推)」，必须在做这些工作之前就拒绝，
// 否则一个 2000 面板 × 16 查询 × 200 变量的构造模板要先白白烧掉几分钟 CPU 才被保存时拒绝。
func checkDashboardImportLimits(d *Dashboard) error {
	if d == nil {
		return fmt.Errorf("仪表盘不能为空")
	}
	if len(d.Panels) > maxDashboardPanels {
		return fmt.Errorf("面板数量为 %d，超过上限 %d（大型 Grafana 模板请拆分导入，或联系管理员调高上限）",
			len(d.Panels), maxDashboardPanels)
	}
	if len(d.Vars) > maxDashboardVars {
		return fmt.Errorf("模板变量不能超过 %d 个", maxDashboardVars)
	}
	for i := range d.Panels {
		p := &d.Panels[i]
		if len(p.Targets) > maxDashboardTargets {
			return fmt.Errorf("面板 %q 的查询不能超过 %d 条", strings.TrimSpace(p.Title), maxDashboardTargets)
		}
		for j := range p.Targets {
			if len(p.Targets[j].Expr) > maxDashboardExpr {
				return fmt.Errorf("面板 %q 的查询表达式不能超过 16 KiB", strings.TrimSpace(p.Title))
			}
		}
	}
	return nil
}
