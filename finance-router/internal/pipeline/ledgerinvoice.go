// ledgerinvoice.go —— 把「发票任务」的单号关联进收支表的「🔗 关联发票任务」列。
//
// 为什么（2026-11-09 用户要求）：
// 收支表这一列要像「🔗 关联申请单ID」那样**关联到审批单号**，不是放发票图片。
// 原来它是个附件列（服务从没写过 → 73 行 100% 空），2026-11-09 已改成
// **超链接（URL）列**（字段 id 不变，仍是 fldKOqsi3j）。
//
// 口径：
//   - 写什么：这张「27发票收集」审批的**单号**（审批编号，如 202609300005）+
//     可点开的审批深链 —— 与「🔗 关联申请单ID」同一种写法（{link, text}）。
//   - 什么时候写：发票任务**一出现**就写（提交后第一次落表时）——
//     和「🔗 关联申请单ID」一样是"关联关系"，与"票收齐没有"是两件事；
//     收齐状态由「发票收集进度」自己表达。
//   - 只填空格子：格子里已经有单号就跳过（**幂等**，重跑不会重复写，也不覆盖人填的）。
//   - 一行对应多张发票单（历史遗留：同一笔采购分两张票）时，文本写成
//     `单号1、单号2`（链接指向第一张），并打日志 —— 新口径是一明细一发票单，不会再有这种。
//   - 解析不到唯一对应的流水行 → 不猜，只回一句原因。
package pipeline

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/feishu"
	"github.com/coffee/finance-router/internal/store"
)

// LedgerInvoiceTaskResult 是一次「补发票任务单号」的结果（给日志/报告用）。
type LedgerInvoiceTaskResult struct {
	LedgerRows []string // 这张发票单解析到的流水行
	Serial     string   // 这张发票单的单号（审批编号）
	Filled     int      // 本次真正写了的行数
	Skipped    int      // 格子里已经有单号 → 跳过的行数
	Reason     string   // 一行都没写时的原因（解析不到行 / 拿不到单号）
}

// ledgerInvoiceLink 是一张发票任务要写进「🔗 关联发票任务」的内容。
type ledgerInvoiceLink struct {
	Serial  string // 审批编号（人看到的"单号"）
	Applink string // 审批深链
	Code    string // 实例 code（只用于日志对照）
}

// ledgerInvoiceWrite 是某一行要写的内容。
type ledgerInvoiceWrite struct {
	RowID string
	Text  string // 显示文本：一个单号，或 `单号1、单号2`
	Link  string // 链接：第一张发票任务的深链
}

// invoiceTaskLink 取一张「27发票收集」的单号与深链。
func invoiceTaskLink(ctx context.Context, cfg *config.Config, c *feishu.Client,
	invoiceCode string) (ledgerInvoiceLink, error) {

	out := ledgerInvoiceLink{Code: invoiceCode, Applink: buildApprovalApplink(cfg, invoiceCode)}
	det, _, err := c.GetInstanceDetail(ctx, invoiceCode)
	if err != nil {
		return out, err
	}
	out.Serial = strings.TrimSpace(det.SerialNumber)
	return out, nil
}

// writeLedgerInvoiceTaskLink 发票单一建出来（还是"待提交"草稿）就把单号写进流水行的
// 「🔗 关联发票任务」。
//
// 为什么不等它落表再写：流水登记一完成发票单就建好了，但申请人可能几天后才提交；
// 这期间流水表这一列空着，看着像"没开票"。单号在草稿阶段就已经分配 → 直接关联。
// 拿不到单号（极少数）就跳过，等提交后由 sync / ledger-invoice 补。
func writeLedgerInvoiceTaskLink(ctx context.Context, cfg *config.Config, c *feishu.Client,
	invoiceCode, ledgerRowID string) error {

	if invoiceCode == "" || ledgerRowID == "" {
		return nil
	}
	flowBase, ok := cfg.Base(config.BaseFlow)
	tableID := cfg.Table(config.BaseFlow, "ledger")
	header := cfg.Field("ledger", "invoice_task")
	if !ok || flowBase.AppToken == "" || tableID == "" || header == "" {
		return fmt.Errorf("配置缺少 flow.ledger 或 invoice_task 列")
	}
	link, err := invoiceTaskLink(ctx, cfg, c, invoiceCode)
	if err != nil {
		return fmt.Errorf("取发票单 %s 的单号: %w", short(invoiceCode), err)
	}
	if link.Serial == "" {
		return nil
	}
	rec, err := c.GetBitableRecord(ctx, flowBase.AppToken, tableID, ledgerRowID)
	if err != nil {
		return fmt.Errorf("读流水行 %s: %w", ledgerRowID, err)
	}
	if cur := strings.TrimSpace(urlText(rec.Fields[header])); cur != "" {
		return nil // 已经有单号（人填的/之前写过）→ 不动
	}
	val := map[string]string{"link": link.Applink, "text": link.Serial}
	if err := c.UpdateBitableRecord(ctx, flowBase.AppToken, tableID, ledgerRowID,
		map[string]any{header: val}); err != nil {
		return fmt.Errorf("写流水行 %s 的「%s」: %w", ledgerRowID, header, err)
	}
	fmt.Printf("  ✓ 流水行 %s「关联发票任务」= %s\n", ledgerRowID, link.Serial)
	return nil
}

// ClearLedgerInvoiceTask 是 clearLedgerInvoiceTask 的导出包装（审批人拒绝发票单时用）：
// 把流水行上指向这张（已被拒的）发票单的「🔗 关联发票任务」清掉，避免残留死链接。
func ClearLedgerInvoiceTask(ctx context.Context, cfg *config.Config, invoiceCode string) error {
	if cfg == nil || invoiceCode == "" {
		return nil
	}
	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)
	return clearLedgerInvoiceTask(ctx, cfg, client, invoiceCode)
}

// WriteLedgerInvoiceTaskLink 是 writeLedgerInvoiceTaskLink 的导出包装（运维/补漏用）：
// 给"指定发票单 + 指定流水行"写一次单号，已填就跳过。
func WriteLedgerInvoiceTaskLink(ctx context.Context, cfgPath, invoiceCode, ledgerRowID string) error {
	p := cfgPath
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
	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)
	return writeLedgerInvoiceTaskLink(ctx, cfg, client, invoiceCode, ledgerRowID)
}

// fillLedgerInvoiceTask 把一张发票收集单的单号写进它对应流水行的
// 「🔗 关联发票任务」。dryRun 为真时只算不写。
func fillLedgerInvoiceTask(ctx context.Context, cfg *config.Config, c *feishu.Client,
	db *store.DB, invoiceCode string, dryRun bool) (*LedgerInvoiceTaskResult, error) {

	res := &LedgerInvoiceTaskResult{}
	link, err := invoiceTaskLink(ctx, cfg, c, invoiceCode)
	res.Serial = link.Serial
	if err != nil {
		return res, fmt.Errorf("取发票单 %s 的单号: %w", short(invoiceCode), err)
	}
	if link.Serial == "" {
		// 拿不到单号就只写链接会把"链接"当单号看，宁可不写（与 applyLinkValue 同一纪律）
		fmt.Printf("  · 发票单 %s 拿不到审批编号 → 「关联发票任务」不写\n", short(invoiceCode))
	}

	// **连已通过的行也要**（它们正是历史漏写的主体）
	plan, err := resolveInvoiceLedgerRowsOpts(ctx, cfg, c, db, invoiceCode, true)
	if err != nil {
		return res, err
	}
	if plan == nil || len(plan.Rows) == 0 {
		res.Reason = "解析不到唯一对应的流水行"
		return res, nil
	}
	res.LedgerRows = plan.Rows

	desired := map[string][]ledgerInvoiceLink{}
	for _, rid := range plan.Rows {
		desired[rid] = []ledgerInvoiceLink{link}
	}
	byID, err := ledgerRowsByID(ctx, cfg, c)
	if err != nil {
		return res, err
	}
	writes, skipped := planLedgerInvoiceLinks(desired, byID)
	res.Skipped = skipped
	filled, err := applyLedgerInvoiceLinks(ctx, cfg, c, writes, dryRun)
	res.Filled = filled
	return res, err
}

// planLedgerInvoiceLinks 决定每行要写哪些单号（**纯函数**，可回归测试）。
//
// 纪律：
//  1. 格子里已经有单号就不再动（幂等，绝不覆盖人填的）；
//  2. 一行多张发票单时合并成 `单号1、单号2`（链接取第一张的深链）；
//  3. 收支表里找不到的行不猜。
func planLedgerInvoiceLinks(desired map[string][]ledgerInvoiceLink,
	byID map[string]ledgerRowView) (writes []ledgerInvoiceWrite, skipped int) {

	ids := make([]string, 0, len(desired))
	for id := range desired {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	for _, rid := range ids {
		row, ok := byID[rid]
		if !ok {
			continue // 行已经被人删了/表里读不到 → 不猜
		}
		if cur := strings.TrimSpace(urlText(row.InvoiceTask)); cur != "" {
			skipped++
			continue
		}
		links := desired[rid]
		var serials []string
		seen := map[string]bool{}
		first := ""
		for _, l := range links {
			s := strings.TrimSpace(l.Serial)
			if s == "" {
				continue
			}
			if seen[s] {
				continue
			}
			seen[s] = true
			serials = append(serials, s)
			if first == "" {
				first = l.Applink
			}
		}
		if len(serials) == 0 {
			continue
		}
		writes = append(writes, ledgerInvoiceWrite{
			RowID: rid,
			Text:  strings.Join(serials, "、"),
			Link:  first,
		})
	}
	return writes, skipped
}

// applyLedgerInvoiceLinks 真正写表。返回写成功的行数。
func applyLedgerInvoiceLinks(ctx context.Context, cfg *config.Config, c *feishu.Client,
	writes []ledgerInvoiceWrite, dryRun bool) (int, error) {

	flowBase, ok := cfg.Base(config.BaseFlow)
	ledgerTable := cfg.Table(config.BaseFlow, "ledger")
	header := cfg.Field("ledger", "invoice_task")
	if !ok || flowBase.AppToken == "" || ledgerTable == "" || header == "" {
		return 0, fmt.Errorf("配置缺少 flow.ledger 或 invoice_task 列")
	}
	filled := 0
	for _, w := range writes {
		if len(strings.Split(w.Text, "、")) > 1 {
			fmt.Printf("  ⚠ 行 %s 对应多张发票单（%s）——文本合并写，链接指向第一张\n",
				w.RowID, w.Text)
		}
		if dryRun {
			filled++
			continue
		}
		// 与「🔗 关联申请单ID」同一种写法：超链接字段必须写 {link, text}
		val := map[string]string{"link": w.Link, "text": w.Text}
		if err := c.UpdateBitableRecord(ctx, flowBase.AppToken, ledgerTable, w.RowID,
			map[string]any{header: val}); err != nil {
			fmt.Printf("  ✗ 流水行 %s 写「%s」失败: %v%s\n", w.RowID, header, err,
				writeDeniedHint(ctx, c, cfg, flowBase.AppToken, err))
			continue
		}
		filled++
	}
	return filled, nil
}

// clearLedgerInvoiceTask 发票任务被撤掉（退回/撤回/判重删除）时，把流水行上
// 指向它的「🔗 关联发票任务」清掉 —— 否则会留一个点不开的死链接。
//
// 只清**链接里确实包含这个实例 code** 的格子：别把后来重提的新单号抹掉。
func clearLedgerInvoiceTask(ctx context.Context, cfg *config.Config, c *feishu.Client,
	invoiceCode string) error {

	flowBase, ok := cfg.Base(config.BaseFlow)
	tableID := cfg.Table(config.BaseFlow, "ledger")
	header := cfg.Field("ledger", "invoice_task")
	if !ok || flowBase.AppToken == "" || tableID == "" || header == "" {
		return fmt.Errorf("配置缺少 flow.ledger 或 invoice_task 列")
	}
	db, derr := store.Open(cfg.Paths.DB)
	if derr != nil {
		return derr
	}
	defer db.Close()
	plan, err := resolveInvoiceLedgerRowsOpts(ctx, cfg, c, db, invoiceCode, true)
	if err != nil || plan == nil || len(plan.Rows) == 0 {
		return err
	}
	byID, err := ledgerRowsByID(ctx, cfg, c)
	if err != nil {
		return err
	}
	for _, rid := range plan.Rows {
		row, ok := byID[rid]
		if !ok {
			continue
		}
		if !strings.Contains(string(row.InvoiceTask), invoiceCode) {
			continue // 格子里不是这张单（后来的新单/人填的）→ 不动
		}
		// ★ 清 URL 字段必须传 null：传 `{"link":"","text":""}` 会被飞书拒
		//   （HTTP 200 code=1254068 URLFieldConvFail）——2026-12-04 发票单被撤回时，
		//   级联作废就卡在这一步：报销核对的行删了、流水行/采购申请表的行留着，
		//   留下"行还在、链接指向已撤单"的半截链路（实测踩到，见 2026-12-08 排查）。
		if err := c.UpdateBitableRecord(ctx, flowBase.AppToken, tableID, rid,
			map[string]any{header: nil}); err != nil {
			return fmt.Errorf("清流水行 %s 的「%s」失败: %w", rid, header, err)
		}
		fmt.Printf("  ✓ 发票任务 %s 已撤销 → 清掉流水行 %s 的「关联发票任务」\n",
			short(invoiceCode), rid)
	}
	return nil
}

// ledgerRowsByID 读一次收支表，按 record_id 建索引（比逐行 GetBitableRecord 省请求）。
func ledgerRowsByID(ctx context.Context, cfg *config.Config, c *feishu.Client) (map[string]ledgerRowView, error) {
	base, ok := cfg.Base(config.BaseFlow)
	tableID := cfg.Table(config.BaseFlow, "ledger")
	if !ok || base.AppToken == "" || tableID == "" {
		return nil, fmt.Errorf("配置缺少 flow.ledger")
	}
	rows, err := listLedgerRows(ctx, cfg, c, base.AppToken, tableID)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]ledgerRowView, len(rows))
	for _, r := range rows {
		byID[r.RecordID] = r
	}
	return byID, nil
}

// LedgerInvoiceTaskOptions 是「把发票任务单号补进收支表」批量回填任务的入参。
type LedgerInvoiceTaskOptions struct {
	CfgPath string
	// DryRun 为真时只打印计划，不写表（**默认 true**，CLI 用 -dry-run=false 才真写）。
	DryRun bool
	// Only 是发票实例 code 白名单；非空时只处理这些单。
	Only []string
	// Limit > 0 时最多处理这么多张单。
	Limit int
}

// BackfillLedgerInvoiceTasks 给「发票收集进度=已通过」的流水行补上「🔗 关联发票任务」单号。
//
// 两阶段：先把所有发票单解析成「流水行 → 单号」（多张单落到同一行时合并），
// 再逐行写一次 —— 这样同一行不会被两张单互相覆盖，重跑也不会重复写。
// 幂等：格子里已有单号就跳过；绝不覆盖人填的。
func BackfillLedgerInvoiceTasks(ctx context.Context, opts LedgerInvoiceTaskOptions) error {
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
	db, err := store.Open(cfg.Paths.DB)
	if err != nil {
		return fmt.Errorf("打开本地库 %s: %w", cfg.Paths.DB, err)
	}
	defer db.Close()
	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)

	reviewBase, ok := cfg.Base(config.BaseReview)
	reviewTable := cfg.Table(config.BaseReview, "review")
	if !ok || reviewBase.AppToken == "" || reviewTable == "" {
		return fmt.Errorf("配置缺少 review base/table")
	}
	rows, err := existingRows(ctx, cfg, client, reviewBase.AppToken, reviewTable)
	if err != nil {
		return fmt.Errorf("读报销核对表失败: %w", err)
	}

	// 发票单 = 核对表里出现过的实例 code（按 code 去重，保序）
	only := map[string]bool{}
	for _, x := range opts.Only {
		if x = strings.TrimSpace(x); x != "" {
			only[x] = true
		}
	}
	codeSet := map[string]bool{}
	var codes []string
	for _, r := range rows {
		if r.Code == "" || codeSet[r.Code] {
			continue
		}
		if len(only) > 0 && !only[r.Code] {
			continue
		}
		codeSet[r.Code] = true
		codes = append(codes, r.Code)
	}
	sort.Strings(codes)
	if opts.Limit > 0 && len(codes) > opts.Limit {
		codes = codes[:opts.Limit]
	}

	fmt.Printf("发票任务单号回填：核对表 %d 行 / %d 张发票单\n", len(rows), len(codes))
	if opts.DryRun {
		fmt.Println("（dry-run：只打印计划，不写表）")
	}

	// ① 收集：发票单 → 单号 → 流水行；多张单落到同一行时合并
	desired := map[string][]ledgerInvoiceLink{}
	noRow, noSerial := 0, 0
	for _, code := range codes {
		link, err := invoiceTaskLink(ctx, cfg, client, code)
		if err != nil {
			fmt.Printf("  ✗ %s 取单号失败: %v\n", short(code), err)
			continue
		}
		if link.Serial == "" {
			noSerial++
			fmt.Printf("  · %s 跳过（拿不到审批编号）\n", short(code))
			continue
		}
		plan, err := resolveInvoiceLedgerRowsOpts(ctx, cfg, client, db, code, true)
		if err != nil {
			fmt.Printf("  ✗ %s 解析流水行失败: %v\n", short(code), err)
			continue
		}
		if plan == nil || len(plan.Rows) == 0 {
			noRow++
			fmt.Printf("  · %s（单号 %s）跳过（解析不到唯一对应的流水行）\n",
				short(code), link.Serial)
			continue
		}
		for _, rid := range plan.Rows {
			desired[rid] = append(desired[rid], link)
		}
		fmt.Printf("  → %s（单号 %s）：流水 %s\n",
			short(code), link.Serial, strings.Join(plan.Rows, ","))
	}

	// ② 逐行写
	byID, err := ledgerRowsByID(ctx, cfg, client)
	if err != nil {
		return err
	}
	writes, rowsSkipped := planLedgerInvoiceLinks(desired, byID)
	if opts.DryRun {
		for _, w := range writes {
			fmt.Printf("  ✓ 行 %s ← %s\n", w.RowID, w.Text)
		}
	}
	rowsFilled, err := applyLedgerInvoiceLinks(ctx, cfg, client, writes, opts.DryRun)
	if err != nil {
		return err
	}

	fmt.Printf("\n汇总：发票单 %d 张（解析不到对应流水行 %d 张、拿不到单号 %d 张）\n",
		len(codes), noRow, noSerial)
	fmt.Printf("      流水行：补上 %d 行、已有单号跳过 %d 行\n",
		rowsFilled, rowsSkipped)
	if opts.DryRun {
		fmt.Println("（dry-run：没有写表；去掉 -dry-run 才会真写）")
	}
	return nil
}
