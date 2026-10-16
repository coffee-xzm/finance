// invoicebackfill.go —— 一次性补开「27发票收集」（**脚本**，不进常驻服务）。
//
// 背景（用户 2026-10-05 口径）：
//
//	收支表里有一批**手工转入**的行 —— 它们在表里，但本地库
//	（purchase_sync.ledger_record_ids / flow_register.ledger_record_id）里没有任何记录。
//	这些行从没走过"采购通过 → 代建发票单"的链路，所以没有人收到「27发票收集」。
//	要按**流水行**逐行补一张，预填能从表格里读到的信息，建完立刻**退回发起人**
//	（飞书里仍显示「审批中」，区别是「提交」待办落在发起人手上 ——
//	**不是**「已撤回」状态，见 docs/archive/30-review/41），让人自己补齐发票/订单截图后提交。
//
// 为什么是脚本不是常驻功能：
//
//	这是一次性历史补账，判据是"本地库差集"，长期跑没有意义；
//	常驻服务只该处理**新发生**的事件。放脚本里还有个好处：默认 dry-run，
//	跑之前能把每一行要写什么、映射成什么选项全部打出来给人过目。
//
// 幂等：CreateInstance 的 uuid 用 `invoice-backfill-<record_id>`。
// 同一行重复跑会被飞书以 60012 拒绝 —— 我们把它当"这行已经建过"跳过，
// 所以脚本可以安全重跑（不需要额外的本地表）。
package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/feishu"
	"github.com/coffee/finance-router/internal/store"
)

// InvoiceBackfillOptions 是补开脚本的入参。
type InvoiceBackfillOptions struct {
	CfgPath string

	// DryRun 为真时只打印计划，不建单（**默认 true**，CLI 用 -dry-run=false 才真写）。
	DryRun bool
	// Only 是 record_id 白名单；非空时只处理这些行（先拿一行试跑用）。
	Only []string
	// Limit > 0 时最多处理这么多行。
	Limit int
	// Direction 只处理该收支方向的行；空串 = 不按方向过滤（默认由 CLI 给「支出」）。
	Direction string
	// IncludeKnown 为真时连"本地库认得"的行也处理（默认 false）。
	IncludeKnown bool
	// IncludeDone 为真时连「发票收集进度=已通过」的行也处理（默认 false）。
	IncludeDone bool
	// ProgressDone 是"已完成"的选项文案（默认由 BackfillInvoices 填 rules.invoice_progress_done）。
	ProgressDone string
	// WithAttachments 为真时把表格附件（🔗 付款/收款截图 → 付款记录，
	// 🔗 关联发票任务 → 发票）转存进表单。要逐张"下载→上传到审批系统"。
	WithAttachments bool
	// SubmitAs 覆盖提交人 user_id（默认用该行「关联人」换出来的 user_id）。
	SubmitAs string
	// GroupFromLedger 为真时「物资所属部门」只认收支表的「项目组」；
	// 默认（false）优先用「27采购申请表」的「项目组」—— 那是审批表单里选的原始值。
	GroupFromLedger bool
	// ReportPath 非空时把结果写成 JSON（给人留痕）。
	ReportPath string
}

// InvoiceBackfillRow 是脚本对一行的处理结果（也用于 JSON 报告）。
type InvoiceBackfillRow struct {
	RecordID     string   `json:"record_id"`
	Note         string   `json:"note"`
	Amount       float64  `json:"amount"`
	Direction    string   `json:"direction"`
	Group        string   `json:"group"`
	Subject      string   `json:"subject"`
	Progress     string   `json:"progress"`
	Submitter    string   `json:"submitter"`
	Action       string   `json:"action"` // skip | plan | created | exists | failed
	Reason       string   `json:"reason"`
	Instance     string   `json:"instance_code"`
	Applink      string   `json:"applink"`
	Prefilled    []string `json:"prefilled"`
	NotPrefilled []string `json:"not_prefilled"`
}

// ledgerBackfillRow 是补开脚本关心的一行流水（只读快照）。
type ledgerBackfillRow struct {
	RecordID   string
	Note       string
	Amount     float64
	Direction  string
	Subject    string
	Group      string
	Progress   string
	AmountFrom string // 金额来源
	FlowID     string // 流水审批ID 原文
	RelatedOID string // 关联人 open_id（多维表格人员列默认给 open_id）
	Related    string // 关联人显示名
	// ApplySerial 是「🔗 关联申请单ID」的显示文本 = 申请编号（如 202609070001）。
	// 用它把流水行对到「27采购申请表」——项目组/采购类别以采购审批填的为准。
	ApplySerial string
	// 附件 file_token
	Screenshots []string
	InvoiceTask []string
}

// purchaseRequestRow 是「27采购申请表」里我们关心的一行（只读快照）。
type purchaseRequestRow struct {
	RecordID     string
	ProjectGroup string
	Category     string // 采购类别
	DetailName   string
}

// BackfillInvoices 是 cmd/invoice-backfill 的落地实现。
func BackfillInvoices(ctx context.Context, opts InvoiceBackfillOptions) error {
	p := opts.CfgPath
	if p == "" {
		f, err := config.FindConfigFile()
		if err != nil {
			return err
		}
		p = f
	}
	cfg, err := config.Load(p)
	if err != nil {
		return err
	}
	if opts.ProgressDone == "" {
		opts.ProgressDone = cfg.Dict.Rules.InvoiceProgressDone
	}
	flowBase, ok := cfg.Base(config.BaseFlow)
	if !ok || flowBase.AppToken == "" {
		return fmt.Errorf("配置缺少 bases.flow")
	}
	ledgerTbl := cfg.Table(config.BaseFlow, "ledger")
	if ledgerTbl == "" {
		return fmt.Errorf("配置缺少 bases.flow.tables.ledger")
	}
	inv, ok := cfg.ApprovalByRole(config.RoleInvoiceCollect)
	if !ok || inv.Code == "" {
		return fmt.Errorf("配置里没有 role=invoice_collect 的审批")
	}

	db, err := store.Open(cfg.Paths.DB)
	if err != nil {
		return fmt.Errorf("打开本地库 %s: %w", cfg.Paths.DB, err)
	}
	defer db.Close()

	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)

	fmt.Printf("配置: %s\n本地库: %s\n收支表: %s\n审批: %s (%s)\n\n",
		p, cfg.Paths.DB, ledgerTbl, inv.NameExpect, inv.Code)

	known, err := db.KnownLedgerRecordIDs(ctx)
	if err != nil {
		return fmt.Errorf("读本地库差集: %w", err)
	}
	rows, err := listLedgerBackfillRows(ctx, cfg, client, flowBase.AppToken, ledgerTbl)
	if err != nil {
		return fmt.Errorf("读收支表: %w", err)
	}
	fmt.Printf("收支表 %d 行，本地库认得 %d 个 record_id\n", len(rows), len(known))

	targets, skipped := selectBackfillRows(rows, known, opts)
	fmt.Printf("命中 %d 行待补开，跳过 %d 行\n", len(targets), len(skipped))
	for _, s := range skipped {
		fmt.Printf("  ⊘ %s %-10s %s\n", s.RecordID, orDash(s.Direction), s.Reason)
	}
	fmt.Println()

	deptByName, _ := loadDepts(ctx, client, db, cfg)
	prIndex, err := loadPurchaseRequestIndex(ctx, cfg, client)
	if err != nil {
		// 采购申请表读不到不该让脚本停下：退回"只用收支表的信息"，并把原因打出来
		fmt.Printf("⚠ 读「27采购申请表」失败（改为只用收支表的信息）: %v\n", err)
		prIndex = map[string]purchaseRequestRow{}
	}
	fmt.Printf("采购申请表索引 %d 个申请编号\n", len(prIndex))

	report := make([]InvoiceBackfillRow, 0, len(targets)+len(skipped))
	report = append(report, skipped...)
	var created, failed int
	for i := range targets {
		r := &targets[i]
		item := rowBase(*r)

		// 项目组：默认以采购申请表为准（审批表单里选的原始值），并对不一致给出告警
		group, groupNote := resolveGroup(r.Group, r.ApplySerial, prIndex, opts.GroupFromLedger)
		category := ""
		if p, ok := prIndex[r.ApplySerial]; ok {
			category = p.Category
		}
		if groupNote != "" {
			// 只入报告；打印放到行头之后（否则这条告警看起来像属于上一行）
			item.NotPrefilled = append(item.NotPrefilled, groupNote)
		}

		form, buyer, prefilled, notPrefilled, err := buildBackfillForm(ctx, cfg, client,
			deptByName, r, group, category, opts)
		item.Submitter = buyer
		item.Prefilled = prefilled
		item.NotPrefilled = notPrefilled
		if err != nil {
			item.Action, item.Reason = "failed", err.Error()
			report = append(report, item)
			failed++
			fmt.Printf("[%d/%d] ✗ %s %s\n", i+1, len(targets), r.RecordID, err)
			continue
		}

		fmt.Printf("[%d/%d] %s  %s  %.2f 元  %s\n", i+1, len(targets), r.RecordID,
			r.Direction, r.Amount, trimNote(r.Note))
		if groupNote != "" {
			fmt.Printf("       ⚠ %s\n", groupNote)
		}
		for _, s := range prefilled {
			fmt.Printf("       ✓ %s\n", s)
		}
		for _, s := range notPrefilled {
			fmt.Printf("       · %s\n", s)
		}
		if opts.DryRun {
			item.Action, item.Reason = "plan", "dry-run：未建单"
			report = append(report, item)
			continue
		}

		uuid := "invoice-backfill-" + r.RecordID
		code, err := client.CreateInstance(ctx, feishu.CreateInstanceRequest{
			ApprovalCode:  inv.Code,
			UserID:        buyer,
			Form:          form,
			UUID:          uuid,
			AllowResubmit: true,
			// 「再次提交」会另开一张新单 → 代建单默认关掉（见 config.PurchaseToInvoice）
			AllowSubmitAgain: cfg.AllowSubmitAgain(),
		})
		if err != nil {
			if strings.Contains(err.Error(), "60012") {
				item.Action, item.Reason = "exists", "uuid 已被占用：这行已经建过（跳过）"
				report = append(report, item)
				fmt.Printf("       ↻ 已经建过（60012），跳过\n")
				continue
			}
			item.Action, item.Reason = "failed", err.Error()
			report = append(report, item)
			failed++
			fmt.Printf("       ✗ 建单失败: %v\n", err)
			continue
		}
		item.Instance = code
		item.Applink = buildApprovalApplink(cfg, code)
		// 退回到发起人 → 让人能在同一实例里补齐附件再提交
		// （实例状态仍是「审批中」，待办里出现「提交」任务；不是「已撤回」）
		if err := rollbackToStart(ctx, client, code, "请补充发票 / 订单截图 / 付款记录后提交"); err != nil {
			item.Action, item.Reason = "created", "建单成功但退回失败："+err.Error()
			report = append(report, item)
			created++
			fmt.Printf("       ⚠ 建单成功（%s）但退回失败: %v\n", short(code), err)
			continue
		}
		item.Action, item.Reason = "created", "已建单并退回发起人（待提交人补齐）"
		report = append(report, item)
		created++
		fmt.Printf("       ✓ 已建单 %s 并退回发起人\n", short(code))
	}

	fmt.Printf("\n汇总：建单 %d，失败 %d，命中 %d（dry-run=%v）\n",
		created, failed, len(targets), opts.DryRun)
	if opts.ReportPath != "" {
		if err := writeBackfillReport(opts.ReportPath, report); err != nil {
			return err
		}
		fmt.Printf("报告: %s\n", opts.ReportPath)
	}
	if failed > 0 {
		return fmt.Errorf("%d 行失败（看上面的 ✗）", failed)
	}
	return nil
}

// selectBackfillRows 是**纯函数**：从全表行 + 本地库差集里挑出要补开的行。
//
// 顺序即判据（先命中先出局）：
//  1. -only 白名单（给了就只认白名单）
//  2. IncludeKnown=false 时，本地库认得 → 出局（这是"手工转入"的核心判据）
//  3. Direction 非空且不符 → 出局（收入/本金不需要发票收集）
//  4. IncludeDone=false 且「发票收集进度=已通过」→ 出局
//  5. Limit 截断
func selectBackfillRows(rows []ledgerBackfillRow, known map[string]string,
	opts InvoiceBackfillOptions) (targets []ledgerBackfillRow, skipped []InvoiceBackfillRow) {

	only := map[string]bool{}
	for _, id := range opts.Only {
		if id = strings.TrimSpace(id); id != "" {
			only[id] = true
		}
	}
	// 保持表里的顺序（新行在后）—— 便于人顺着看。
	for _, r := range rows {
		item := rowBase(r)
		if len(only) > 0 && !only[r.RecordID] {
			continue
		}
		if !opts.IncludeKnown {
			if src, ok := known[r.RecordID]; ok {
				item.Action, item.Reason = "skip", "本地库认得（"+src+"）"
				skipped = append(skipped, item)
				continue
			}
		}
		if opts.Direction != "" && r.Direction != opts.Direction {
			item.Action, item.Reason = "skip", "收支方向="+orDash(r.Direction)+"，不是"+opts.Direction
			skipped = append(skipped, item)
			continue
		}
		if !opts.IncludeDone && opts.ProgressDone != "" && r.Progress == opts.ProgressDone {
			item.Action, item.Reason = "skip", "发票收集进度已是「"+opts.ProgressDone+"」"
			skipped = append(skipped, item)
			continue
		}
		targets = append(targets, r)
	}
	if opts.Limit > 0 && len(targets) > opts.Limit {
		for _, r := range targets[opts.Limit:] {
			item := rowBase(r)
			item.Action = "skip"
			item.Reason = fmt.Sprintf("-limit %d 截断", opts.Limit)
			skipped = append(skipped, item)
		}
		targets = targets[:opts.Limit]
	}
	return targets, skipped
}

// rowBase 把只读快照转成报告行（后续再填 action/建单结果）。
func rowBase(r ledgerBackfillRow) InvoiceBackfillRow {
	return InvoiceBackfillRow{
		RecordID: r.RecordID, Note: r.Note, Amount: r.Amount, Direction: r.Direction,
		Group: r.Group, Subject: r.Subject, Progress: r.Progress,
	}
}

// backfillFormInput 是**纯函数**渲染表单所需的全部输入
// （网络相关的部分 —— 换 user_id、转存附件 —— 由 buildBackfillForm 先做完）。
type backfillFormInput struct {
	BuyerUserID string // 已换好的 user_id
	BuyerLabel  string // 只用于打印说明（关联人姓名）
	Group       string
	Note        string
	Subject     string
	AmountFrom  string
	// Category 是「27采购申请表」的「采购类别」（匹配得到时非空）——
	// 它比流水行的「科目 / 去向」更接近发票单要的「物资种类」。
	Category string

	// 附件：已转存成审批系统 file code 的列表；没有转存请求时留空。
	WithAttachments bool
	PayCodes        []string
	InvoiceCodes    []string
	// RawScreenshotCount / RawInvoiceCount 是表格里原本有几个附件，
	// 用来区分"表格里就没有"和"有但转存失败"。
	RawScreenshotCount int
	RawInvoiceCount    int
	// TransferNotes 是附件转存过程中产生的说明（失败/跳过），原样带进 notPrefilled。
	TransferNotes []string
}

// buildBackfillForm 用表格里的信息组装「27发票收集」表单。
//
// 映射（能用就用，不能用**留空**并在 notPrefilled 里说明理由）：
//
//	购买人       ← 关联人（多维表格人员列给的是 open_id → 换 user_id）
//	物资所属部门 ← 🔗 项目组（经 dept_alias 后查部门字典）
//	名称         ← 🔗 备注 里的"品名"部分 + purchase_to_invoice.name_suffix
//	资金来源     ← 金额来源（rules.fund_source_map）
//	物资种类     ← 🔗 科目 / 去向（rules.material_type_map）
//	付款记录     ← 🔗 付款/收款截图（-attachments 时转存）
//	发票         ← 🔗 关联发票任务（-attachments 时转存）
//
// 表格里没有对应来源的控件（订单截图 / 是否为支付宝付款）一律不写。
func buildBackfillForm(ctx context.Context, cfg *config.Config, client *feishu.Client,
	deptByName map[string]string, r *ledgerBackfillRow, group, category string,
	opts InvoiceBackfillOptions,
) (form []map[string]any, buyer string, prefilled, notPrefilled []string, err error) {

	in := backfillFormInput{
		BuyerLabel:         r.Related,
		Group:              group,
		Category:           category,
		Note:               r.Note,
		Subject:            r.Subject,
		AmountFrom:         r.AmountFrom,
		WithAttachments:    opts.WithAttachments,
		RawScreenshotCount: len(r.Screenshots),
		RawInvoiceCount:    len(r.InvoiceTask),
	}

	// ── 提交人 / 购买人（open_id → user_id）──
	switch {
	case opts.SubmitAs != "":
		buyer = opts.SubmitAs
	case r.RelatedOID != "":
		uid, cerr := GetUserIDByOpenID(ctx, client, r.RelatedOID)
		if cerr != nil {
			notPrefilled = append(notPrefilled,
				fmt.Sprintf("购买人：关联人 %s（%s）换 user_id 失败：%v", r.Related, r.RelatedOID, cerr))
		} else {
			buyer = uid
		}
	}
	if buyer == "" {
		return nil, "", nil, notPrefilled,
			fmt.Errorf("这一行没有可用的提交人（关联人为空且未指定 -as）")
	}
	in.BuyerUserID = buyer

	// ── 附件转存（网络动作；失败只记说明，不中断）──
	if opts.WithAttachments {
		payCodes, payNotes, _ := transferBitableAttachments(ctx, client,
			ledgerTableID(cfg), r.Screenshots, "付款记录")
		invCodes, invNotes, _ := transferBitableAttachments(ctx, client,
			ledgerTableID(cfg), r.InvoiceTask, "发票")
		in.PayCodes, in.InvoiceCodes = payCodes, invCodes
		in.TransferNotes = append(append([]string{}, payNotes...), invNotes...)
	}

	form, prefilled, notPrefilled = renderBackfillForm(cfg, deptByName, in, notPrefilled)
	if len(form) == 0 {
		return nil, buyer, prefilled, notPrefilled,
			fmt.Errorf("一个控件都没填出来（表格里缺 关联人/项目组/备注）")
	}
	return form, buyer, prefilled, notPrefilled, nil
}

// renderBackfillForm 是**纯函数**：把输入渲染成审批表单控件。
// notPrefilled 只做追加（把"换 user_id 失败"之类的既有说明带下去）。
func renderBackfillForm(cfg *config.Config, deptByName map[string]string,
	in backfillFormInput, notPrefilled []string) (form []map[string]any, prefilled, notes []string) {

	notes = notPrefilled
	form = []map[string]any{}
	const role = config.RoleInvoiceCollect

	// 购买人
	if id := cfg.Control(role, "buyer"); id != "" && in.BuyerUserID != "" {
		form = append(form, map[string]any{"id": id, "type": "contact", "value": []string{in.BuyerUserID}})
		who := in.BuyerLabel
		if who == "" {
			who = "关联人"
		}
		prefilled = append(prefilled, fmt.Sprintf("购买人 = %s（%s）", in.BuyerUserID, who))
	}

	// 物资所属部门 ← 项目组
	if id := cfg.Control(role, "departments"); id != "" {
		deptName := cfg.DeptAlias(in.Group)
		if od := deptByName[deptName]; od != "" {
			form = append(form, map[string]any{"id": id, "type": "department",
				"value": []map[string]any{{"open_id": od}}})
			prefilled = append(prefilled, fmt.Sprintf("物资所属部门 = %s（项目组=%s）", deptName, in.Group))
		} else {
			notes = append(notes,
				fmt.Sprintf("物资所属部门：项目组 %q（别名 %q）查不到 open_department_id", in.Group, deptName))
		}
	}

	// 名称 ← 备注里的品名
	if id := cfg.Control(role, "name"); id != "" {
		if v := backfillInvoiceName(cfg, in.Note); v != "" {
			form = append(form, map[string]any{"id": id, "type": "input", "value": v})
			prefilled = append(prefilled, fmt.Sprintf("名称 = %s", v))
		} else {
			notes = append(notes, "名称：备注为空，取不到品名")
		}
	}

	// 资金来源 ← 金额来源
	if id := cfg.Control(role, "fund_source"); id != "" {
		if in.AmountFrom == "" {
			notes = append(notes, "资金来源：流水行没有「金额来源」")
		} else if text := cfg.Dict.Rules.FundSourceMap[in.AmountFrom]; text == "" {
			notes = append(notes, fmt.Sprintf("资金来源：金额来源 %q 没有映射（宁留空）", in.AmountFrom))
		} else if val := cfg.OptionValue(role, "资金来源", text); val == "" {
			notes = append(notes,
				fmt.Sprintf("资金来源：选项 %q 在字典里没有 value（补 options.invoice_collect）", text))
		} else {
			form = append(form, map[string]any{"id": id, "type": "radioV2", "value": val})
			prefilled = append(prefilled, fmt.Sprintf("资金来源 = %s（金额来源=%s）", text, in.AmountFrom))
		}
	}

	// 物资种类 ← 采购申请的「采购类别」（优先）→ 流水行的「科目 / 去向」
	if id := cfg.Control(role, "material_type"); id != "" {
		text, src := materialTypeText(cfg, in.Category, in.Subject)
		switch {
		case text == "":
			notes = append(notes, fmt.Sprintf(
				"物资种类：采购类别 %q / 科目 %q 都判不出（宁留空）", orDash(in.Category), orDash(in.Subject)))
		case cfg.OptionValue(role, "物资种类", text) == "":
			notes = append(notes, fmt.Sprintf("物资种类：选项 %q 在字典里没有 value", text))
		default:
			form = append(form, map[string]any{"id": id, "type": "radioV2",
				"value": cfg.OptionValue(role, "物资种类", text)})
			prefilled = append(prefilled, fmt.Sprintf("物资种类 = %s（%s）", text, src))
		}
	}

	// 附件：付款记录 / 发票
	if in.WithAttachments {
		if id := cfg.Control(role, "payment_att"); id != "" {
			if len(in.PayCodes) > 0 {
				form = append(form, map[string]any{"id": id, "type": "attachmentV2", "value": in.PayCodes})
				prefilled = append(prefilled, fmt.Sprintf("付款记录 = %d 张（🔗 付款/收款截图）", len(in.PayCodes)))
			} else if in.RawScreenshotCount == 0 {
				notes = append(notes, "付款记录：流水行没有「🔗 付款/收款截图」")
			}
		}
		if id := cfg.Control(role, "invoice_att"); id != "" {
			if len(in.InvoiceCodes) > 0 {
				form = append(form, map[string]any{"id": id, "type": "attachmentV2", "value": in.InvoiceCodes})
				prefilled = append(prefilled, fmt.Sprintf("发票 = %d 张（🔗 关联发票任务）", len(in.InvoiceCodes)))
			} else if in.RawInvoiceCount == 0 {
				notes = append(notes, "发票：流水行没有「🔗 关联发票任务」")
			}
		}
		notes = append(notes, in.TransferNotes...)
	} else if in.RawScreenshotCount > 0 || in.RawInvoiceCount > 0 {
		notes = append(notes, fmt.Sprintf(
			"附件未转存（加 -attachments 才会转）：截图 %d 张、发票任务 %d 张",
			in.RawScreenshotCount, in.RawInvoiceCount))
	}

	return form, prefilled, notes
}

// materialTypeText 决定发票单「物资种类」写什么，以及这句映射的来源说明。
//
// 顺序：采购申请的「采购类别」→ 流水行的「科目 / 去向」。
// 前者是审批表单里选的，离"买的什么"更近；两者都可能判不出（返回空串）。
func materialTypeText(cfg *config.Config, category, subject string) (text, source string) {
	if category != "" {
		if v := cfg.Dict.Rules.PurchaseCategoryMap[category]; v != "" {
			return v, "采购类别=" + category
		}
	}
	if subject != "" {
		if v := cfg.Dict.Rules.MaterialTypeMap[subject]; v != "" {
			return v, "科目=" + subject
		}
	}
	return "", ""
}

// resolveGroup 决定「物资所属部门」用哪个项目组。
//
// 默认以「27采购申请表」的「项目组」为准（审批表单里选的原始值）；收支表里那一列
// 可能是导入时手填错的 —— 2026-10-05 实测 3 行不一致（流水写"机械组"，
// 审批表单其实是 无人机组/飞镖组）。不一致时返回一句告警，写进报告给人看。
func resolveGroup(ledgerGroup, serial string, index map[string]purchaseRequestRow,
	preferLedger bool) (group, note string) {

	pr, matched := index[serial]
	if preferLedger || !matched || pr.ProjectGroup == "" {
		return ledgerGroup, ""
	}
	if ledgerGroup != "" && ledgerGroup != pr.ProjectGroup {
		return pr.ProjectGroup, fmt.Sprintf(
			"项目组不一致：收支表=%s，采购申请表=%s（申请编号 %s）→ 用采购申请表的",
			ledgerGroup, pr.ProjectGroup, orDash(serial))
	}
	return pr.ProjectGroup, ""
}

// loadPurchaseRequestIndex 读「27采购申请表」，按「申请编号」的显示文本建索引。
//
// 读不到（没配 base / 没权限）不是致命错误：调用方会退回"只用收支表的信息"。
func loadPurchaseRequestIndex(ctx context.Context, cfg *config.Config,
	c *feishu.Client) (map[string]purchaseRequestRow, error) {

	out := map[string]purchaseRequestRow{}
	base, ok := cfg.Base(config.BasePurchaseRequest)
	if !ok || base.AppToken == "" {
		return out, fmt.Errorf("配置里没有 bases.purchase_request")
	}
	tbl := cfg.Table(config.BasePurchaseRequest, "request")
	if tbl == "" {
		return out, fmt.Errorf("配置里没有 bases.purchase_request.tables.request")
	}
	F := func(k string) string { return cfg.Field("purchase", k) }
	recs, err := c.SearchBitableRecordsAll(ctx, base.AppToken, tbl,
		feishu.SearchOptions{PageSize: 500,
			FieldNames: []string{F("apply_link"), F("group"), F("category"), F("detail_name")}})
	if err != nil {
		return out, err
	}
	resolver := newApplySerialResolver(c)
	for _, r := range recs {
		// 索引键必须是**真申请编号**（历史行的文本可能是"查看采购审批"链接文案）
		serial := resolver.serialOfRaw(ctx, r.Fields[F("apply_link")])
		if serial == "" {
			continue
		}
		out[serial] = purchaseRequestRow{
			RecordID:     r.RecordID,
			ProjectGroup: textOfField(r.Fields[F("group")]),
			Category:     textOfField(r.Fields[F("category")]),
			DetailName:   textOfField(r.Fields[F("detail_name")]),
		}
	}
	return out, nil
}

// urlText 取 URL 单元格的显示文本（超链接字段的 text 段）。
//
// 用途：收支表「🔗 关联申请单ID」与服务写的采购申请表「申请编号」的 text
// 都是**申请编号**（如 202609070001），可以据此把两张表对上。
func urlText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var one struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &one) == nil && strings.TrimSpace(one.Text) != "" {
		return strings.TrimSpace(one.Text)
	}
	var arr []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &arr) == nil && len(arr) > 0 {
		return strings.TrimSpace(arr[0].Text)
	}
	return ""
}

// backfillInvoiceName 从流水行备注里取"品名"再拼后缀。
//
// 备注的形态是 `项目名称 ｜ 品名(规格) ×数量`（见 ledgerNote），所以取 "｜" 之后那段、
// 去掉 " ×N" 尾巴。没有 "｜" 时整段当品名。都取不到就返回空串（调用方留空）。
func backfillInvoiceName(cfg *config.Config, note string) string {
	item := strings.TrimSpace(note)
	// 分隔符线上实测是**半角** "|"（ledgerNote 写的是全角 "｜"）—— 两种都认。
	if i := strings.IndexAny(item, "|｜"); i >= 0 {
		_, size := utf8.DecodeRuneInString(item[i:]) // 半角 1 字节、全角 3 字节
		item = strings.TrimSpace(item[i+size:])
	}
	if i := strings.LastIndex(item, " ×"); i > 0 {
		item = strings.TrimSpace(item[:i])
	}
	if item == "" {
		return ""
	}
	// 「名称（选填，采购提示）」是单行文本，别把整段长备注塞进去
	if r := []rune(item); len(r) > 100 {
		item = string(r[:100])
	}
	return item + cfg.Dict.PurchaseToInvoice.NameSuffix
}

// GetUserIDByOpenID 用 open_id 换 user_id（contact 权限）。
//
// 为什么需要：收支表「关联人」是人员列，多维表格接口默认回 **open_id**（ou_…），
// 而审批表单的 contact 控件与 CreateInstance 的 user_id 都按 **user_id** 走
// （实测：传 open_id 会被当成不存在的用户）。
func GetUserIDByOpenID(ctx context.Context, c *feishu.Client, openID string) (string, error) {
	if openID == "" {
		return "", fmt.Errorf("open_id 为空")
	}
	raw, err := c.RawGet(ctx, "/contact/v3/users/"+openID+"?user_id_type=open_id")
	if err != nil {
		return "", err
	}
	var wrapper struct {
		User struct {
			UserID string `json:"user_id"`
			OpenID string `json:"open_id"`
		} `json:"user"`
	}
	if err := json.Unmarshal(raw, &wrapper); err != nil {
		return "", fmt.Errorf("解析用户 %s: %w", openID, err)
	}
	if wrapper.User.UserID == "" {
		return "", fmt.Errorf("用户 %s 的响应里没有 user_id", openID)
	}
	return wrapper.User.UserID, nil
}

// transferBitableAttachments 把多维表格附件单元格里的文件转成审批系统的 file code。
//
// 链路：file_token → 临时下载直链（24h）→ 下载 → 上传审批系统 → code。
// **单张失败只记一条说明、继续**：附件是"锦上添花"，不该让整行建单失败。
func transferBitableAttachments(ctx context.Context, c *feishu.Client, tableID string,
	tokens []string, label string) (out []string, notes []string, err error) {

	if len(tokens) == 0 {
		return nil, nil, nil
	}
	if tableID == "" {
		return nil, []string{label + "：配置里没有收支表 table_id，附件没转"}, nil
	}
	// 多维表格的附件要带 bitablePerm（高级权限表没有它会 403）
	urls, err := c.BatchGetTmpDownloadURL(ctx, tokens, feishu.BitablePermExtra(tableID, 0, nil))
	if err != nil {
		return nil, []string{fmt.Sprintf("%s：取临时下载链接失败（%v）", label, err)}, nil
	}
	for i, u := range urls {
		if u.TmpDownloadURL == "" {
			notes = append(notes, fmt.Sprintf("%s：第 %d 张没有临时链接", label, i+1))
			continue
		}
		var buf bytes.Buffer
		res, derr := c.DownloadTmpURL(ctx, u.TmpDownloadURL, &buf)
		if derr != nil {
			notes = append(notes, fmt.Sprintf("%s：第 %d 张下载失败（%v）", label, i+1, derr))
			continue
		}
		name := fmt.Sprintf("%s-%d%s", label, i+1, extByContentType(res.ContentType))
		code, uerr := c.UploadApprovalFile(ctx, name, "attachment", buf.Bytes())
		if uerr != nil {
			notes = append(notes, fmt.Sprintf("%s：第 %d 张上传审批系统失败（%v）", label, i+1, uerr))
			continue
		}
		out = append(out, code)
	}
	return out, notes, nil
}

// rollbackToStart 把刚建的实例退回到发起人（找不到 PENDING 任务就报错，让人工接手）。
func rollbackToStart(ctx context.Context, client *feishu.Client, instanceCode, reason string) error {
	det, _, err := client.GetInstanceDetail(ctx, instanceCode)
	if err != nil {
		return fmt.Errorf("读详情失败（需人工退回）: %w", err)
	}
	var task *feishu.TaskItem
	for i := range det.TaskList {
		if strings.EqualFold(det.TaskList[i].Status, "PENDING") {
			task = &det.TaskList[i]
			break
		}
	}
	if task == nil {
		return fmt.Errorf("没有 PENDING 任务可退回（需人工处理）")
	}
	if err := client.SpecifiedRollback(ctx, task.UserID, task.ID, []string{"START"}, reason); err != nil {
		return fmt.Errorf("退回失败（需人工退回）: %w", err)
	}
	return nil
}

// listLedgerBackfillRows 只读全表，取补开脚本要看的列。
func listLedgerBackfillRows(ctx context.Context, cfg *config.Config, c *feishu.Client,
	appToken, tableID string) ([]ledgerBackfillRow, error) {

	recs, err := c.SearchBitableRecordsAll(ctx, appToken, tableID,
		feishu.SearchOptions{PageSize: 500})
	if err != nil {
		return nil, err
	}
	F := func(k string) string { return cfg.Field("ledger", k) }
	out := make([]ledgerBackfillRow, 0, len(recs))
	resolver := newApplySerialResolver(c)
	for i := range recs {
		f := recs[i].Fields
		r := ledgerBackfillRow{
			RecordID:   recs[i].RecordID,
			Note:       textOfField(f[F("note")]),
			Amount:     floatVal(f[F("amount")]),
			Direction:  textOfField(f[F("direction")]),
			Subject:    textOfField(f[F("subject")]),
			Group:      textOfField(f[F("group")]),
			Progress:   textOfField(f[F("invoice_progress")]),
			AmountFrom: textOfField(f[F("amount_source")]),
			FlowID:     string(f[F("flow_id")]),
			// 身份键：文本是申请编号就直接用；是"查看采购审批"这类文案时顺链接查真编号
			ApplySerial: resolver.serialOfRaw(ctx, f[F("apply_link")]),
		}
		r.RelatedOID, r.Related = personOfField(f[F("related_user")])
		r.Screenshots = attachmentTokens(f[F("screenshots")])
		r.InvoiceTask = attachmentTokens(f[F("invoice_task")])
		out = append(out, r)
	}
	return out, nil
}

// personOfField 从人员单元格里取第一个人的 id + 姓名（多维表格默认给 open_id）。
func personOfField(raw json.RawMessage) (id, name string) {
	if len(raw) == 0 {
		return "", ""
	}
	var arr []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if json.Unmarshal(raw, &arr) != nil || len(arr) == 0 {
		return "", ""
	}
	return arr[0].ID, arr[0].Name
}

// attachmentTokens 取附件单元格里的全部 file_token（拿不到的跳过）。
func attachmentTokens(raw json.RawMessage) []string {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	list, err := feishu.ParseAttachmentCell(raw)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, a := range list {
		if a.FileToken != "" {
			out = append(out, a.FileToken)
		}
	}
	return out
}

// ledgerTableID 取收支表 table_id（附件转存的 bitablePerm 要它）。
func ledgerTableID(cfg *config.Config) string {
	return cfg.Table(config.BaseFlow, "ledger")
}

// trimNote 把长备注裁短，只用于终端打印。
func trimNote(s string) string {
	r := []rune(s)
	if len(r) > 60 {
		return string(r[:60]) + "…"
	}
	return s
}

// writeBackfillReport 写 JSON 报告（原子写：先写 .tmp 再 rename）。
func writeBackfillReport(path string, rows []InvoiceBackfillRow) error {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	blob := map[string]any{
		"generated_at": time.Now().Format(time.RFC3339),
		"rows":         rows,
	}
	b, err := json.MarshalIndent(blob, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
