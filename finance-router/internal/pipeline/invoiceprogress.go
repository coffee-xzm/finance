// invoiceprogress.go —— 把「发票收集单」的最终状态同步回流水行的「发票收集进度」。
//
// 为什么要单独一段（2026-10-05 用户报「流水表中很多发票收集进度没有和发票收集同步」）：
// 原来只有一条路 —— `purchase_sync`（服务代建的发票单才有记录）。于是：
//
//	· 本人**自建**的发票收集单（不是我们代建的）→ 没有链路 → 流水行永远停在「待办」；
//	· 历史流水行（9/28 导入的）根本没有 purchase_sync → 同理。
//
// 实测：`55C54C37`（碳板 83）与 `3ACF73EA`（3mm玻纤板 810）10/03 就已通过，
// 对应的流水行还写着「待办」。
//
// 现在的解析顺序（每一步都要求**唯一命中**，不确定就什么都不写并说明原因）：
//
//	① purchase_sync 直连（服务代建的单）→ 它记着这张采购对应的全部流水行；
//	② 核对表那一行已经解析出的「关联采购审批号」→ 收支表里「🔗 关联申请单ID」文本
//	   相同的行（多个候选时用发票单「名称」里的品名收敛）；
//	③ 都没有 → 不猜，打印一句"解析不到"。
package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/feishu"
	"github.com/coffee/finance-router/internal/store"
)

// invoiceProgressPlan 是"该把哪些流水行标成已通过"的结论。
type invoiceProgressPlan struct {
	Rows   []string // 要写「已通过」的 record_id
	Source string   // 怎么解析出来的（打日志/查账用）
}

// resolveInvoiceLedgerRows 解析一张发票收集单对应的流水行（不写表）。
func resolveInvoiceLedgerRows(ctx context.Context, cfg *config.Config, c *feishu.Client,
	db *store.DB, invoiceCode string) (*invoiceProgressPlan, error) {
	return resolveInvoiceLedgerRowsOpts(ctx, cfg, c, db, invoiceCode, false)
}

// resolveInvoiceLedgerRowsOpts 是 resolveInvoiceLedgerRows 的实现。
//
// includeDone 为真时**连「发票收集进度」已经是「已通过」的流水行也返回**：
// 补写「🔗 关联发票任务」要用（进度早就写过、这一列却一直是空的，
// 见 ledgerinvoice.go）。写进度那条路必须用 false —— 否则会对已通过的行重复 PATCH。
func resolveInvoiceLedgerRowsOpts(ctx context.Context, cfg *config.Config, c *feishu.Client,
	db *store.DB, invoiceCode string, includeDone bool) (*invoiceProgressPlan, error) {

	// ① 本地留痕直连。明细口径的发票单只对应它那一个明细的流水行，
	//    不能回落到整笔采购（否则一张票通过会把别的明细也标成已通过）。
	if db != nil {
		if it, ok, err := db.InvoiceItemByInvoice(ctx, invoiceCode); err == nil && ok {
			if it.LedgerRecordID == "" {
				return &invoiceProgressPlan{
					Source: fmt.Sprintf("invoice_item（采购 %s 明细 %d 无流水行）", short(it.PurchaseInstanceCode), it.ItemIndex),
				}, nil
			}
			return &invoiceProgressPlan{
				Rows:   []string{it.LedgerRecordID},
				Source: fmt.Sprintf("invoice_item（采购 %s 明细 %d）", short(it.PurchaseInstanceCode), it.ItemIndex),
			}, nil
		}
		if p, ok, err := db.PurchaseByInvoice(ctx, invoiceCode); err == nil && ok && len(p.LedgerRecordIDs) > 0 {
			return &invoiceProgressPlan{
				Rows:   p.LedgerRecordIDs,
				Source: fmt.Sprintf("purchase_sync（采购 %s）", short(p.PurchaseInstanceCode)),
			}, nil
		}
	}

	// ② 核对表的「关联采购审批号」→ 收支表里同一申请编号的行
	//
	// ★ 身份键必须是**真申请编号**：这里曾经直接拿字段文本当编号，而流水行的
	//   「🔗 关联申请单ID」文本是"查看采购审批"这种按钮文案 —— 文案相同就互相命中，
	//   一张发票单通过会把别人的流水行一起标成「已通过」（2026-10-07 EA990239 事故）。
	//   现在：文本是纯编号才直接用，否则顺链接里的实例 code 查实例的 serial_number。
	serials := map[string]bool{}
	hint := ""
	resolver := newApplySerialResolver(c)
	if rows, err := instanceRows(ctx, cfg, c, invoiceCode); err == nil {
		fieldNo := cfg.Field(config.BaseReview, "purchase_approval_no")
		for _, r := range rows {
			if no := resolver.serialOfRaw(ctx, r.Fields[fieldNo]); no != "" {
				serials[no] = true
			}
		}
	}
	hint, dept := invoiceFormHints(ctx, cfg, c, invoiceCode)
	if len(serials) == 0 && hint == "" {
		return nil, nil
	}

	ledger, err := listLedgerRows(ctx, cfg, c, mustFlowToken(cfg), cfg.Table(config.BaseFlow, "ledger"))
	if err != nil {
		return nil, err
	}
	done := cfg.Dict.Rules.InvoiceProgressDone
	if includeDone {
		done = "" // 补写附件时不能把已通过的行排除掉
	}
	candidates := pickLedgerBySerial(ledger, serials, done,
		func(raw json.RawMessage) string { return resolver.serialOfRaw(ctx, raw) })
	if len(candidates) == 0 {
		// ③ 品名兜底：发票单「名称」里的品名 + 该单「物资所属部门」→ 唯一命中一行
		//    （补上"采购申请表的金额与流水行金额对不上"的漏网，例如
		//     流水行 62.90 是 2 件焊锡，而采购申请表记的是单件 31.45）
		if hint == "" {
			return nil, nil
		}
		var byName []ledgerRowView
		for _, l := range ledger {
			if done != "" && l.Progress == done {
				continue
			}
			if !itemNameMatches(hint, ledgerItemName(l.Note)) {
				continue
			}
			if dept != "" && l.Direction == "支出" && !deptMatches(cfg, dept, l.ProjectGroup) {
				continue
			}
			byName = append(byName, l)
		}
		if len(byName) == 1 {
			return &invoiceProgressPlan{
				Rows:   []string{byName[0].RecordID},
				Source: fmt.Sprintf("品名=%s + 部门=%s 唯一命中", hint, orDash(dept)),
			}, nil
		}
		if len(byName) > 1 {
			fmt.Printf("  · 发票单 %s 按品名 %q 命中 %d 行，不唯一 → 不写（请人工核）\n",
				short(invoiceCode), hint, len(byName))
		}
		return nil, nil
	}

	// 多个候选（同一笔采购有多条明细）→ 用品名收敛；只有一个候选就直接用
	if len(candidates) > 1 && hint != "" {
		var narrowed []ledgerRowView
		for _, l := range candidates {
			if itemNameMatches(hint, ledgerItemName(l.Note)) {
				narrowed = append(narrowed, l)
			}
		}
		if len(narrowed) > 0 {
			candidates = narrowed
		}
	}
	ids := make([]string, 0, len(candidates))
	for _, l := range candidates {
		ids = append(ids, l.RecordID)
	}
	return &invoiceProgressPlan{
		Rows:   ids,
		Source: fmt.Sprintf("关联采购审批号 %s（核对表）", strings.Join(keysOf(serials), "/")),
	}, nil
}

// pickLedgerBySerial 按"身份键"给一张发票单挑出该写「已通过」的流水行。
//
// 纯函数（可回归测试）。身份键的取法：
//
//	① 行的「🔗 关联申请单ID」**显示文本是纯编号** → 直接用；
//	② 否则用 resolve（顺链接里的实例 code 查审批实例的 serial_number）；
//	③ 两者都拿不到合法编号 → 这一行不参与匹配（留给品名兜底或人工）。
//
// ★ 回归锁：`looksLikeApplySerial` 在**取到之后还要再判一次** —— 就算 resolve
// 出于任何原因返回了"查看采购审批"这类文案（2026-10-07 事故就是这么串的），
// 也不会因为"文案相同"而互相命中。
func pickLedgerBySerial(ledger []ledgerRowView, serials map[string]bool, done string,
	resolve func(json.RawMessage) string) []ledgerRowView {

	var out []ledgerRowView
	for _, l := range ledger {
		if done != "" && l.Progress == done {
			continue // 已经是「已通过」，不用再写（也让本函数幂等）
		}
		key := l.ApplySerial
		if !looksLikeApplySerial(key) && resolve != nil {
			key = resolve(l.ApplyRaw)
		}
		if !looksLikeApplySerial(key) {
			continue
		}
		if serials[key] {
			out = append(out, l)
		}
	}
	return out
}

// markInvoiceCollected 发票收齐（发票收集单审批通过）后，把对应的流水行
// 「发票收集进度」写为「已通过」。
//
// 2026-10-05 起不再只认 purchase_sync：本人自建的发票单走"核对表 → 关联采购审批号 → 流水行"。
func markInvoiceCollected(ctx context.Context, cfg *config.Config, client *feishu.Client,
	invoiceInstanceCode string) error {

	db, err := store.Open(cfg.Paths.DB)
	if err != nil {
		return err
	}
	defer db.Close()

	plan, err := resolveInvoiceLedgerRows(ctx, cfg, client, db, invoiceInstanceCode)
	if err != nil {
		return err
	}
	if plan == nil || len(plan.Rows) == 0 {
		// 注意：这里包含"该写的那行已经是「已通过」"这种**正常**情况，别误报成故障
		fmt.Printf("  · 发票单 %s 没有需要补写的流水行"+
			"（可能：该写的那行已是「已通过」／自建单没有「关联采购审批号」／品名+部门不唯一）\n",
			short(invoiceInstanceCode))
	} else {
		base, ok := cfg.Base(config.BaseFlow)
		tableID := cfg.Table(config.BaseFlow, "ledger")
		header := cfg.Field("ledger", "invoice_progress")
		done := cfg.Dict.Rules.InvoiceProgressDone
		if !ok || tableID == "" || header == "" || done == "" {
			return fmt.Errorf("配置缺少 flow.ledger 或 invoice_progress 口径")
		}
		for _, rid := range plan.Rows {
			if err := client.UpdateBitableRecord(ctx, base.AppToken, tableID, rid,
				map[string]any{header: done}); err != nil {
				return fmt.Errorf("更新流水行 %s 失败: %w%s", rid, err,
					writeDeniedHint(ctx, client, cfg, base.AppToken, err))
			}
		}
		fmt.Printf("  ✓ 发票收齐 → 流水 %d 行「%s」已写「%s」（%s）\n",
			len(plan.Rows), header, done, plan.Source)
	}

	// ★ 2026-11-09：发票任务的**单号**也写进流水行的「🔗 关联发票任务」
	//   （超链接列，口径同「🔗 关联申请单ID」，见 ledgerinvoice.go）。
	//   放在进度写完之后 —— 这一列只给「发票收集进度=已通过」的行写；
	//   幂等（格子里已有单号就跳过），失败不影响已经写好的进度。
	if res, ferr := fillLedgerInvoiceTask(ctx, cfg, client, db, invoiceInstanceCode, false); ferr != nil {
		fmt.Printf("  ⚠ 写「关联发票任务」失败（可跑 ledger-invoice 补）: %v\n", ferr)
	} else if res.Filled > 0 {
		fmt.Printf("  ✓ 发票任务单号 %s → 流水 %d 行「关联发票任务」（%s）\n",
			res.Serial, res.Filled, planSourceOr(plan))
	}
	return nil
}

// planSourceOr 只在日志里用：plan 可能是 nil（进度已通过），给个占位。
func planSourceOr(plan *invoiceProgressPlan) string {
	if plan == nil || plan.Source == "" {
		return "已通过的流水行"
	}
	return plan.Source
}

// SyncInvoiceProgressOptions 是"对账补写"的入参。
type SyncInvoiceProgressOptions struct {
	CfgPath string
	DryRun  bool
	// LookbackDays 回看多少天内的发票实例（默认 90）。
	LookbackDays int
	// Quiet 为真时只在"真有动作"时打印（每日定时对账用）。
	Quiet bool
}

// SyncInvoiceProgress 扫一遍近期的「27发票收集」实例：**已通过**的，
// 把对应流水行的「发票收集进度」补成「已通过」。
//
// 用途：① 修历史漏写（自建单没有链路，见文件头）；② 服务停机期间漏掉的事件兜底。
// 幂等：已是「已通过」的行会被 resolveInvoiceLedgerRows 直接排除。
func SyncInvoiceProgress(ctx context.Context, opts SyncInvoiceProgressOptions) error {
	return syncInvoiceProgress(ctx, opts)
}

func syncInvoiceProgress(ctx context.Context, opts SyncInvoiceProgressOptions) error {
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

	days := opts.LookbackDays
	if days <= 0 {
		days = 90
	}
	now := time.Now()
	var items []feishu.InstanceSearchItem
	for from := now.AddDate(0, 0, -days); from.Before(now); from = from.AddDate(0, 0, 30) {
		to := from.AddDate(0, 0, 30)
		if to.After(now) {
			to = now
		}
		batch, err := client.QueryInstances(ctx, feishu.InstanceQueryRequest{
			ApprovalCode: inv.Code, From: from, To: to, UserIDType: "user_id"})
		if err != nil {
			return err
		}
		items = append(items, batch...)
	}
	if !opts.Quiet {
		fmt.Printf("对账：近 %d 天「27发票收集」%d 个实例\n", days, len(items))
	}

	// ★ 2026-12-12：预读一次收支表，用来跳过"进度早已是已通过"的行。
	//   为什么必须跳过：DB 直连映射（invoice_item→流水行）不经过 pickLedgerBySerial 的
	//   done 过滤，旧逻辑每小时都会把已通过的行重复 PATCH 一遍；一旦实例列表出现重复
	//   （飞书分页 bug），写量被放大 100 倍 —— 这正是 12 月初 API 用量暴涨的主因之一。
	ledgerByID, lerr := ledgerRowsByID(ctx, cfg, client)
	if lerr != nil {
		return fmt.Errorf("读收支表（进度对账）: %w", lerr)
	}
	done := cfg.Dict.Rules.InvoiceProgressDone

	approved, fixed, skipped, already := 0, 0, 0, 0
	seenCodes := map[string]bool{}
	for _, it := range items {
		if it.Instance.Code == "" || seenCodes[it.Instance.Code] {
			continue // 防御：分页异常时同一实例可能重复返回
		}
		seenCodes[it.Instance.Code] = true
		if !strings.EqualFold(it.Instance.Status, "APPROVED") &&
			store.StateWord(it.Instance.Status) != "已通过" {
			continue
		}
		approved++
		plan, err := resolveInvoiceLedgerRows(ctx, cfg, client, db, it.Instance.Code)
		if err != nil {
			fmt.Printf("  ⚠ %s 解析失败: %v\n", short(it.Instance.Code), err)
			continue
		}
		var need []string
		if plan != nil {
			for _, rid := range plan.Rows {
				if row, ok := ledgerByID[rid]; ok && done != "" && row.Progress == done {
					continue // 已经是「已通过」，不用再写
				}
				need = append(need, rid)
			}
		}
		if len(need) == 0 {
			if plan != nil && len(plan.Rows) > 0 {
				already++
			} else {
				skipped++
			}
			continue
		}
		if opts.DryRun {
			fmt.Printf("  → %s（%s）应写 %d 行：%s\n",
				it.Instance.SerialID, short(it.Instance.Code), len(need), strings.Join(need, ","))
			fixed += len(need)
			continue
		}
		fmt.Printf("  → %s（%s）应写 %d 行：%s\n",
			it.Instance.SerialID, short(it.Instance.Code), len(need), strings.Join(need, ","))
		wrote := 0
		base, _ := cfg.Base(config.BaseFlow)
		header := cfg.Field("ledger", "invoice_progress")
		for _, rid := range need {
			if err := client.UpdateBitableRecord(ctx, base.AppToken,
				cfg.Table(config.BaseFlow, "ledger"), rid,
				map[string]any{header: done}); err != nil {
				fmt.Printf("    ✗ %s: %v\n", rid, err)
				continue
			}
			fixed++
			wrote++
		}
		// ★ 2026-11-09：顺手把发票任务单号写进流水行「🔗 关联发票任务」（幂等，格子里有就跳过）。
		//   quiet（每晚自动对账）只在"这次确实补了进度"时做，避免每天把整表翻一遍；
		//   历史上"进度早写对、附件一直空"的行由一次性回填（cmd/ledger-invoice）负责。
		if wrote > 0 || !opts.Quiet {
			if res, ferr := fillLedgerInvoiceTask(ctx, cfg, client, db, it.Instance.Code, false); ferr != nil {
				fmt.Printf("    ⚠ 转存发票附件失败: %v\n", ferr)
			} else if res.Filled > 0 {
				fmt.Printf("    ⊕ 发票任务单号 %s → 流水 %d 行「关联发票任务」\n", res.Serial, res.Filled)
			}
		}
	}
	if !opts.Quiet || fixed > 0 {
		fmt.Printf("对账：已通过实例 %d 个 → 补写流水行 %d 个（已是最新 %d 个，解析不到对应行 %d 个）\n",
			approved, fixed, already, skipped)
	}
	if opts.DryRun {
		fmt.Println("（dry-run：没有写表）")
	}
	return nil
}

// invoiceFormHints 取这张发票收集单的两个"线索"（一次读实例详情）：
//
//	nameHint = 「名称（选填，采购提示）」里的品名（去掉 `-采购审批` 后缀）；
//	dept     = 「物资所属部门」的第一个部门名。
//
// 代建时我们写的是 `<费用明细名>-采购审批`，正好拿来在"同一笔采购多条明细"时收敛。
func invoiceFormHints(ctx context.Context, cfg *config.Config, c *feishu.Client, code string) (nameHint, dept string) {
	det, _, err := c.GetInstanceDetail(ctx, code)
	if err != nil {
		return "", ""
	}
	ws, err := feishu.ParseForm(det.Form)
	if err != nil {
		return "", ""
	}
	for _, w := range ws {
		switch {
		case strings.Contains(w.Name, "名称（选填"):
			name := strings.TrimSpace(jsonRawToString(w.Value))
			nameHint = strings.TrimSuffix(name, cfg.Dict.PurchaseToInvoice.NameSuffix)
		case strings.Contains(w.Name, "物资所属部门"), strings.Contains(w.Name, "归属组"):
			if ds := deptNames(w.Value); len(ds) > 0 {
				dept = ds[0]
			}
		}
	}
	return nameHint, dept
}

// deptMatches 发票单上的部门与流水行的「项目组」是否指同一个组（走 dept_alias）。
func deptMatches(cfg *config.Config, invoiceDept, ledgerGroup string) bool {
	if invoiceDept == "" || ledgerGroup == "" {
		return false
	}
	return cfg.DeptAlias(invoiceDept) == cfg.DeptAlias(ledgerGroup)
}

// ledgerItemName 取流水行备注里的品名段（`项目名 ｜ 品名(规格) ×N` → `品名(规格)`）。
func ledgerItemName(note string) string {
	item := strings.TrimSpace(note)
	if i := strings.IndexAny(item, "|｜"); i >= 0 {
		item = strings.TrimSpace(item[i+len("|"):])
	}
	if i := strings.LastIndex(item, " ×"); i > 0 {
		item = strings.TrimSpace(item[:i])
	}
	return item
}

// itemNameMatches 品名是否对得上（双向包含；空的一侧视为不匹配）。
func itemNameMatches(hint, item string) bool {
	hint, item = strings.TrimSpace(hint), strings.TrimSpace(item)
	if hint == "" || item == "" {
		return false
	}
	return strings.Contains(item, hint) || strings.Contains(hint, item)
}

func keysOf(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func mustFlowToken(cfg *config.Config) string {
	b, _ := cfg.Base(config.BaseFlow)
	return b.AppToken
}

// SyncInvoiceProgressQuiet 与 SyncInvoiceProgress 同一件事，但只打印有动作的行。
//
// 给每日定时对账用：没事的时候不该往日志里刷 45 行"看过了"。
func SyncInvoiceProgressQuiet(ctx context.Context, cfgPath string) (int, error) {
	return 0, syncInvoiceProgress(ctx, SyncInvoiceProgressOptions{CfgPath: cfgPath, Quiet: true})
}
