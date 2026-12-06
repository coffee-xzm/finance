// Package config 加载 config.yml。
//
// 约定（用户指定）：真实配置在 config.yml，不进 git；config.example.yml 进 git，
// 是配置项的唯一文档来源。缺必填项时明确报错，不静默用默认值。
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	// Path 是本次加载所用的配置文件路径（不来自 YAML，由 Load 填入）。
	// 常驻服务内部再调 pipeline 时，用它保证用的是同一份配置。
	Path         string            `yaml:"-"`
	Server       Server            `yaml:"server"`
	Feishu       Feishu            `yaml:"feishu"`
	OCR          OCR               `yaml:"ocr"`
	PDF          PDF               `yaml:"pdf"`
	DetailByKind map[string]string `yaml:"detail_by_kind"`
	Review       Review            `yaml:"review"`
	Matching     Matching          `yaml:"matching"`
	Notify       Notify            `yaml:"notify"`
	Paths        Paths             `yaml:"paths"`
	Export       Export            `yaml:"export"`
	// FlowRegister 是「27-流水登记」这一步的租户参数（登记人是谁）。
	FlowRegister FlowRegister `yaml:"flow_register"`
	// Remind 是"每 N 天提醒一次"的租户参数（2026-10-05 用户要求）。
	Remind Remind `yaml:"remind"`
	// PurchaseBalance 是"采购通过后，把所属项目组的可用余额私信给提交人"的租户参数
	// （2026-10-13 用户要求）。
	PurchaseBalance PurchaseBalance `yaml:"purchase_balance"`
	// Dict 是静态配置字典（字段名/控件 id/选项/rules…）。用 inline 展开到顶层，
	// 于是 config.yml 里可以直接写 approvals: / fields: / options: / rules: 等。
	// 见 dict.go。
	Dict Dict `yaml:",inline"`
}

// Export 是「选择性下载」的落盘配置（见 docs/archive/30-review/32 §5.4）。
type Export struct {
	// Root 是本机产物根目录；留空 = data/export。
	Root string `yaml:"root"`
	// NASRoot 是 NAS 挂载点；留空 = 不复制。
	NASRoot string `yaml:"nas_root"`
	// Zip 控制是否额外产出 <out>.zip（默认 true）。
	Zip *bool `yaml:"zip"`
	// Naming 是命名模板；留空 = 内置默认（与插件侧共用同一份向量）。
	Naming string `yaml:"naming"`
	// GroupBy: department | month | none；留空 = department。
	GroupBy string `yaml:"group_by"`
	// MaxFilesPerBatch 单批文件数上限，防止一次把爆发期全拖下来。
	MaxFilesPerBatch int `yaml:"max_files_per_batch"`
}

// Remind 是周期性提醒的租户参数。
//
//	① 发票收集单停在"待提交"（代建后撤回给本人）→ 提醒**提交人**补齐并提交；
//	② 收支表里**不是服务写的那行**（登记人 ≠ 财务插件）缺字段 → 汇总提醒责任人。
//
// 为什么要落 config：收件人 user_id、插件在「登记人」列里的身份都是**租户数据**，
// 不进公开仓库（`docs/archive/30-review/27` 的纪律）。
type Remind struct {
	// IntervalDays 是提醒间隔（默认 7 天）：同一目标在这个窗口内只提醒一次。
	IntervalDays int `yaml:"interval_days"`
	// MinAgeDays 是"至少挂了几天才提醒"（默认 7）：
	// 刚代建出来的单子不该当天就被催。
	MinAgeDays int `yaml:"min_age_days"`
	// LookbackDays 是扫描发票实例的回看天数（默认 90）。
	LookbackDays int `yaml:"lookback_days"`
	// FinanceOpenID 是「登记人」列里代表**服务/财务插件**的身份（open_id）。
	// 留空 = 启动时从"服务确实写过的行"自动学一次（学不到就跳过流水表那部分并告警）。
	FinanceOpenID string `yaml:"finance_open_id"`
	// LedgerRecipientUserID 是"流水行缺字段"汇总的收件人（user_id）。
	LedgerRecipientUserID string `yaml:"ledger_recipient_user_id"`
	// MaxRowsPerMessage 单条汇总最多列几行（默认 30，防止私信变成一屏刷不完）。
	MaxRowsPerMessage int `yaml:"max_rows_per_message"`
}

// RemindInterval 返回提醒间隔（默认 7 天）。
func (c *Config) RemindInterval() time.Duration {
	d := c.Remind.IntervalDays
	if d <= 0 {
		d = 7
	}
	return time.Duration(d) * 24 * time.Hour
}

// RemindMinAge 返回"至少挂了几天才提醒"（默认 7 天）。
func (c *Config) RemindMinAge() time.Duration {
	d := c.Remind.MinAgeDays
	if d <= 0 {
		d = 7
	}
	return time.Duration(d) * 24 * time.Hour
}

// RemindLookback 返回发票实例的回看天数（默认 90 天）。
func (c *Config) RemindLookback() time.Duration {
	d := c.Remind.LookbackDays
	if d <= 0 {
		d = 90
	}
	return time.Duration(d) * 24 * time.Hour
}

// PurchaseBalance 是"采购审批通过后，把该采购「所属项目组」的可用余额私信给提交人"的配置。
//
// 余额维护在**另一张多维表格**（人工维护的「项目组可用余额」，一行一个项目组）。
// 我们只读它，从不写：
//
//	🔗 项目组（单选）→ 与该采购的「所属项目组」同名匹配
//	可用余额（公式）  → 私信里报给提交人的数
//
// 纪律：app_token / table 是**租户数据**，只放 config.yml（仓库公开）；
// 这张表读不到、或没有这个项目组，都只告警、**绝不影响采购链路**。
type PurchaseBalance struct {
	// Enabled 显式关闭这个功能（默认开；但没配 app_token/table 时自动关）。
	Enabled *bool `yaml:"enabled"`
	// AppToken / Table 是「项目组可用余额」表。
	AppToken string `yaml:"app_token"`
	Table    string `yaml:"table"`
	// GroupField / BalanceField 是列名覆盖（默认「🔗 项目组」/「可用余额」）。
	GroupField   string `yaml:"group_field"`
	BalanceField string `yaml:"balance_field"`
}

// PurchaseBalanceOn 判断这个功能开不开：显式关掉、或没配表 → 关（静默跳过）。
func (c *Config) PurchaseBalanceOn() bool {
	if c.PurchaseBalance.Enabled != nil && !*c.PurchaseBalance.Enabled {
		return false
	}
	return strings.TrimSpace(c.PurchaseBalance.AppToken) != "" &&
		strings.TrimSpace(c.PurchaseBalance.Table) != ""
}

// PurchaseBalanceGroupField 返回"项目组"列名（默认「🔗 项目组」）。
func (c *Config) PurchaseBalanceGroupField() string {
	if s := strings.TrimSpace(c.PurchaseBalance.GroupField); s != "" {
		return s
	}
	return "🔗 项目组"
}

// PurchaseBalanceField 返回"可用余额"列名（默认「可用余额」）。
func (c *Config) PurchaseBalanceField() string {
	if s := strings.TrimSpace(c.PurchaseBalance.BalanceField); s != "" {
		return s
	}
	return "可用余额"
}

// FlowRegister 是「27-流水登记」的租户参数。
//
// 用户 2026-09-21 定的新流程：采购审批通过 → 先给**财务登记人**开一张预填好的
// 「27-流水登记」（同时私信通知），他核对/补全后提交（该表单无审批人 → 提交即通过）
// → 用登记单的数据**覆盖**「27 - 收支表」对应行 → 再给采购提交人开「27发票收集」。
//
// ★ 登记人的 user_id 属于租户数据，**刻意不写进源码**（仓库公开），只放 config.yml。
type FlowRegister struct {
	// UserID 是登记人的 user_id（租户内一致，跨应用通用）。
	UserID string `yaml:"user_id"`
	// UserName 只用于日志/消息文案（可空）。
	UserName string `yaml:"user_name"`
	// Disabled 置 true 时退回旧流程（采购通过直接给提交人开票），用于应急。
	Disabled bool `yaml:"disabled"`
	// Mode 决定"采购通过后怎么把流水交给登记人"：
	//   auto（默认）= 看审批定义自动选：有**真实审批人节点** → draft；只有"自动通过"
	//                  → notify。定义改好了自动切回来，不用改配置。
	//   draft        = 代建预填好的登记单并"退回到发起"，人工补全后提交、审批人通过
	//                  （要求该审批有真实审批人：节点是"自动通过"时建单即 APPROVED，
	//                   没有待办可退回 —— 实测 10112 no permission over task）。
	//   notify       = 不代建审批，只私信登记人待登记内容，由他自己开「27-流水登记」；
	//                  提交即通过后系统按备注/金额匹配到流水行并覆盖。
	//   off          = 不做流水登记这一步（等于旧流程）
	Mode string `yaml:"mode"`

	// PerPurchaseSince 是"一采购一张流水登记单"口径的生效时间（RFC3339）。
	//
	// 用户 2026-11-30 口径：采购通过后**直接**给提交人开发票单（每条明细一张），
	// 流水登记改成**一笔采购一张**，登记单金额 = 该采购所有明细金额之和；登记单通过后
	// 把共有信息（是否走流动资金 / 金额去向 / 转账截图 / 转账日期）回写到这笔采购的
	// **所有**流水行，但**不覆盖各行自己的金额**（一行 = 一条明细）。
	//
	// 只有 purchase_sync.created_at 不早于它的采购才走新口径；更早的采购（含在途的
	// 待填登记单）继续按"每条明细一张登记单、登记完成后开票"的旧口径跑完。
	// 空串 = 关闭新口径（全部按旧口径）。
	PerPurchaseSince string `yaml:"per_purchase_since"`

	// AutoGuardSince 是"流水登记单提交后自动校验（自动通过/退回）"的生效时间（RFC3339）。
	//
	// 用户 2026-12-06 口径：采购审批自动创建的流水登记单交给**采购提交人**发起并预填；
	// 提交后服务校验「支出金额 = 采购明细合计」与 4 个预填项（类型/是否走流动资金/
	// 金额去向/转账日期），全部一致就扮演登记人（肖瑞帆）自动同意，不一致就退回发起人。
	//
	// 只有**建单时间**不早于它的登记单才参与自动判定；空串 = 关闭。
	// 单独设一个时间点（而不是复用 per_purchase_since）：上线时已经积压的
	// 在途登记单仍由登记人手动收尾，不参与自动判定。
	AutoGuardSince string `yaml:"auto_guard_since"`
}

// PerPurchaseRegisterSince 返回"一采购一张流水登记单"的生效时间点。
// 未配置或格式不对返回 (zero,false)。
func (c *Config) PerPurchaseRegisterSince() (time.Time, bool) {
	s := strings.TrimSpace(c.FlowRegister.PerPurchaseSince)
	if s == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// RegisterUserID 返回登记人 user_id（未配置则空）。
func (c *Config) RegisterUserID() string { return c.FlowRegister.UserID }

// AutoGuardSince 返回"流水登记单提交后自动校验"的生效时间点。
// 未配置或格式不对返回 (zero,false)。
func (c *Config) AutoGuardSince() (time.Time, bool) {
	s := strings.TrimSpace(c.FlowRegister.AutoGuardSince)
	if s == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// RegisterMode 归一化后的模式：auto / off / draft / notify（未配置 = auto）。
func (c *Config) RegisterMode() string {
	m := strings.ToLower(strings.TrimSpace(c.FlowRegister.Mode))
	if m == "" {
		return "auto"
	}
	return m
}

// ZipEnabled 返回是否打 zip（默认 true）。
func (e Export) ZipEnabled() bool {
	if e.Zip == nil {
		return true
	}
	return *e.Zip
}

// PDF 去化配置。Qwen3-VL 不支持 PDF 输入，必须在本地光栅化为 PNG。
type PDF struct {
	Rasterizer string `yaml:"rasterizer"` // pdftoppm | pdftocairo | gs | convert
	DPI        int    `yaml:"dpi"`
	MaxPages   int    `yaml:"max_pages"`
	TmpDir     string `yaml:"tmp_dir"`
}

type Server struct {
	Listen string `yaml:"listen"`
}

type Feishu struct {
	AppID        string `yaml:"app_id"`
	AppSecret    string `yaml:"app_secret"`
	ApprovalCode string `yaml:"approval_code"`
	// ApprovalNameExpect 是"我期望 approval_code 对应的审批叫什么"。
	// 非空时，启动会去飞书解析该 code 的真实名称并比对；对不上就拒绝启动。
	// 目的：租户里有多个审批表单（实测有 4 个），config 里填错一个 code
	// 不会有任何报错，只会静默地一条事件都收不到、或收到别的表单的数据。
	ApprovalNameExpect string `yaml:"approval_name_expect"`
	// ApprovalAppID 是拼 applink 用的飞书审批小程序 appId。
	// 留空则用内置的平台默认值（该值对所有租户相同，不是本项目的 app_id）。
	ApprovalAppID string    `yaml:"approval_app_id"`
	UserID        string    `yaml:"user_id"`       // 走 tasks/search 路径时的查询用户（open_id）
	UserIDType    string    `yaml:"user_id_type"`  // open_id | union_id | user_id
	AdminOpenID   string    `yaml:"admin_open_id"` // 收件人 open_id（★ 必须是本应用的 open_id）
	AdminUserID   string    `yaml:"admin_user_id"` // 收件人 user_id（租户内一致，跨应用通用）
	BaseURL       string    `yaml:"base_url"`
	Bitable       Bitable   `yaml:"bitable"`
	Subscribe     Subscribe `yaml:"subscribe"`
	// Approvals 是角色化的审批定义绑定（role → code + 期望名称）。
	// 旧的单个 approval_code 仍兼容（见 ApprovalByRole）。
	Approvals []ApprovalRole `yaml:"approvals"`
}

type Bitable struct {
	AppToken string            `yaml:"app_token"`
	Tables   map[string]string `yaml:"tables"`
	// Bases 是多文档结构：base 名（review/flow）→ app_token + tables。
	// 旧配置只有单个 app_token 时，视为 review base（见 Base()）。
	Bases map[string]BaseConfig `yaml:"bases"`
}

type Subscribe struct {
	Approval             bool `yaml:"approval"`
	BitableRecordChanged bool `yaml:"bitable_record_changed"`
}

type OCR struct {
	Provider       string  `yaml:"provider"`
	BaseURL        string  `yaml:"base_url"`
	APIKey         string  `yaml:"api_key"`
	Model          string  `yaml:"model"`
	ResponseFormat string  `yaml:"response_format"`
	EnableThinking bool    `yaml:"enable_thinking"`
	Temperature    float64 `yaml:"temperature"`
	MaxTokens      int     `yaml:"max_tokens"`
	ImageDetail    string  `yaml:"image_detail"`
	MaxEdgePx      int     `yaml:"max_edge_px"`
	JPEGQuality    int     `yaml:"jpeg_quality"`
	TimeoutSeconds int     `yaml:"timeout_seconds"`
	Concurrency    int     `yaml:"concurrency"`
}

// Review 是人工审核策略。
type Review struct {
	// AutoPassClean: 核对结果=一致 时自动把「人工审核」设为通过。
	// 语义：**只有出错的行才需要人** —— 没察觉到错误就不打扰人。
	AutoPassClean *bool `yaml:"auto_pass_clean"`

	// AutoRejectBad: 核对结论属于**明确有问题**的那几类（重复 / 购买方不符 /
	// 一张发票单里有多张发票 / 未识别到发票）时，是否把审批**退回到发起人**
	// （rollback 到 START）。
	//
	// ★ 2026-11-06 用户口径：除了「存疑」都直接退回；
	// ★ 2026-11-23 用户改口：**不再自动退回**（默认 false）—— 退回会把待办从审批人
	//   手里拿走、审批人就没法"通过/拒绝"，反而不方便操作。问题单一直挂着「审批中」，
	//   表里照常写「核对结果/差异说明」，由审批人（肖瑞帆）决定。
	AutoRejectBad *bool `yaml:"auto_reject_bad"`

	// MultiInvoiceRejectSince 是「一张发票单只允许一张发票」的生效时间（RFC3339）。
	//
	// 该时刻之后**发起**的实例，识别出多张发票就直接退回发起人；更早发起的实例不追溯，
	// 仍按原来的"支付宝可多张发票"口径处理 —— 否则历史单会被新规则误退。
	// 空串 = 这条规则关闭。
	MultiInvoiceRejectSince string `yaml:"multi_invoice_reject_since"`
}

// AutoPass 返回是否自动通过（默认 true）。
func (r Review) AutoPass() bool {
	if r.AutoPassClean == nil {
		return true
	}
	return *r.AutoPassClean
}

// AutoReject 返回是否自动退回"明确有问题"的单（默认 false，见 2026-11-23 口径）。
func (r Review) AutoReject() bool {
	if r.AutoRejectBad == nil {
		return false
	}
	return *r.AutoRejectBad
}

// MultiInvoiceRejectFrom 返回「多张发票即退回」的生效时刻；未配置或格式不对返回 (zero,false)。
func (r Review) MultiInvoiceRejectFrom() (time.Time, bool) {
	s := strings.TrimSpace(r.MultiInvoiceRejectSince)
	if s == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

type Matching struct {
	AmountToleranceCent   int64   `yaml:"amount_tolerance_cent"`
	PaymentAfterOrderDays int     `yaml:"payment_after_order_days"`
	CounterpartyThreshold float64 `yaml:"counterparty_threshold"`
}

type Notify struct {
	CadenceDays         []int `yaml:"cadence_days"`
	MaxPerPersonPerWeek int   `yaml:"max_per_person_per_week"`
}

type Paths struct {
	DB         string `yaml:"db"`
	BackupDir  string `yaml:"backup_dir"`
	BackupKeep int    `yaml:"backup_keep"`
}

// Load 读取配置文件并填默认值。
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取配置 %s: %w", path, err)
	}
	if len(b) == 0 {
		return nil, fmt.Errorf("配置 %s 是空文件 —— 请复制 config.example.yml 并填入真实值", path)
	}
	var c = Config{Dict: DefaultDict()}
	if err := yaml.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("解析配置 %s: %w", path, err)
	}
	if c.Feishu.BaseURL == "" {
		c.Feishu.BaseURL = "https://open.feishu.cn/open-apis"
	}
	if c.Paths.DB == "" {
		c.Paths.DB = "data/finance.db"
	}
	if c.PDF.Rasterizer == "" {
		c.PDF.Rasterizer = "pdftoppm"
	}
	if c.PDF.DPI == 0 {
		// ★ 2026-10-16 与 docs/12 的裁定对齐：150 会漏读小字，兜底也用 300
		//   （线上 config.yml 本来显式写着 300，这里只是"配置缺这一段"时的兜底）。
		c.PDF.DPI = 300
	}
	if c.PDF.MaxPages == 0 {
		c.PDF.MaxPages = 5
	}
	if c.PDF.TmpDir == "" {
		c.PDF.TmpDir = "data/tmp"
	}
	c.Path = path
	if c.Export.Root == "" {
		c.Export.Root = "data/export"
	}
	if c.Export.GroupBy == "" {
		c.Export.GroupBy = "department"
	}
	if c.Export.MaxFilesPerBatch == 0 {
		c.Export.MaxFilesPerBatch = 2000
	}
	if c.DetailByKind == nil {
		// ★ 2026-10-16 与 docs/29 的实测对齐：order/payment 在 low 下
		//   支付宝交易号完全读不出来 → 兜底也改成 high。
		c.DetailByKind = map[string]string{
			"invoice": "high",
			"order":   "high",
			"payment": "high",
		}
	}
	return &c, nil
}

// FindConfigFile 从当前目录向上找 config.yml。
//
// 会跳过零字节文件：仓库里若存在空的同名占位文件（历史遗留），不应让它
// 截住查找 —— 否则从仓库根运行时只会得到一句"配置是空的"，掩盖了真正的配置。
func FindConfigFile() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	var skipped []string
	for i := 0; i < 5; i++ {
		p := filepath.Join(dir, "config.yml")
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			if st.Size() > 0 {
				return p, nil
			}
			skipped = append(skipped, p)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	if len(skipped) > 0 {
		return "", fmt.Errorf("跳过 %d 个空配置占位文件 %v，未找到可用的 config.yml\n"+
			"  请复制 config.example.yml 为 config.yml 并填入真实值", len(skipped), skipped)
	}
	return "", fmt.Errorf("在 %s 及其上级目录未找到 config.yml", mustGetwd())
}

func mustGetwd() string {
	d, _ := os.Getwd()
	return d
}

// ValidateRecon 校验只读侦察阶段所需的必填项。
//
// 注意：approval_code **不是**读取单条审批实例的必要条件 ——
// 只有"按审批定义枚举实例"这一条路径需要它。另有按用户任务查询的路径
// （POST /approval/v4/tasks/search，只传 user_id 即可），见 Server.UserID。
func (c *Config) ValidateRecon() error {
	var missing []string
	if c.Feishu.AppID == "" {
		missing = append(missing, "feishu.app_id")
	}
	if c.Feishu.AppSecret == "" {
		missing = append(missing, "feishu.app_secret")
	}
	if c.Feishu.ApprovalCode == "" && c.Feishu.UserID == "" {
		missing = append(missing,
			"feishu.approval_code 或 feishu.user_id（二选一：前者按定义枚举，后者按待办任务枚举）")
	}
	if len(missing) > 0 {
		return fmt.Errorf("配置缺少必填项：%v", missing)
	}
	return nil
}
