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

	// ① purchase_sync 直连
	if db != nil {
		if p, ok, err := db.PurchaseByInvoice(ctx, invoiceCode); err == nil && ok && len(p.LedgerRecordIDs) > 0 {
			return &invoiceProgressPlan{
				Rows:   p.LedgerRecordIDs,
				Source: fmt.Sprintf("purchase_sync（采购 %s）", short(p.PurchaseInstanceCode)),
			}, nil
		}
	}

	// ② 核对表的「关联采购审批号」→ 收支表里同一申请编号的行
	serials := map[string]bool{}
	hint := ""
	if rows, err := instanceRows(ctx, cfg, c, invoiceCode); err == nil {
		fieldNo := cfg.Field(config.BaseReview, "purchase_approval_no")
		for _, r := range rows {
			if no := textOfField(r.Fields[fieldNo]); no != "" {
				serials[no] = true
			}
		}
	}
	hint = invoiceNameHint(ctx, cfg, c, invoiceCode)
	if len(serials) == 0 && hint == "" {
		return nil, nil
	}

	ledger, err := listLedgerRows(ctx, cfg, c, mustFlowToken(cfg), cfg.Table(config.BaseFlow, "ledger"))
	if err != nil {
		return nil, err
	}
	done := cfg.Dict.Rules.InvoiceProgressDone
	var candidates []ledgerRowView
	for _, l := range ledger {
		if done != "" && l.Progress == done {
			continue // 已经是「已通过」，不用再写（也让本函数幂等）
		}
		if l.ApplySerial != "" && serials[l.ApplySerial] {
			candidates = append(candidates, l)
		}
	}
	if len(candidates) == 0 {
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
		fmt.Printf("  · 发票单 %s 解析不到对应的流水行（自建单且核对表里没有「关联采购审批号」？）\n",
			short(invoiceInstanceCode))
		return nil
	}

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
	return nil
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

	approved, fixed, skipped := 0, 0, 0
	for _, it := range items {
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
		if plan == nil || len(plan.Rows) == 0 {
			skipped++
			continue
		}
		fmt.Printf("  → %s（%s）应写 %d 行：%s\n",
			it.Instance.SerialID, short(it.Instance.Code), len(plan.Rows), strings.Join(plan.Rows, ","))
		if opts.DryRun {
			fixed += len(plan.Rows)
			continue
		}
		base, _ := cfg.Base(config.BaseFlow)
		header := cfg.Field("ledger", "invoice_progress")
		done := cfg.Dict.Rules.InvoiceProgressDone
		for _, rid := range plan.Rows {
			if err := client.UpdateBitableRecord(ctx, base.AppToken,
				cfg.Table(config.BaseFlow, "ledger"), rid,
				map[string]any{header: done}); err != nil {
				fmt.Printf("    ✗ %s: %v\n", rid, err)
				continue
			}
			fixed++
		}
	}
	if !opts.Quiet || fixed > 0 {
		fmt.Printf("对账：已通过实例 %d 个 → 补写流水行 %d 个（解析不到对应行的 %d 个）\n",
			approved, fixed, skipped)
	}
	if opts.DryRun {
		fmt.Println("（dry-run：没有写表）")
	}
	return nil
}

// invoiceNameHint 取发票收集单「名称（选填，采购提示）」里的品名（去掉后缀）。
//
// 代建时我们写的是 `<费用明细名>-采购审批`，正好可以拿来在"同一笔采购多条明细"时收敛。
func invoiceNameHint(ctx context.Context, cfg *config.Config, c *feishu.Client, code string) string {
	det, _, err := c.GetInstanceDetail(ctx, code)
	if err != nil {
		return ""
	}
	ws, err := feishu.ParseForm(det.Form)
	if err != nil {
		return ""
	}
	for _, w := range ws {
		if !strings.Contains(w.Name, "名称（选填") {
			continue
		}
		name := strings.TrimSpace(jsonRawToString(w.Value))
		return strings.TrimSuffix(name, cfg.Dict.PurchaseToInvoice.NameSuffix)
	}
	return ""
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
