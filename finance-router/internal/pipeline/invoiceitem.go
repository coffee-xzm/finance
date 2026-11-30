// invoiceitem.go —— 「一个明细 = 一张发票单」的开票（2026-11-03 用户定）。
//
// 口径：每条费用明细的流水登记（flow_register）变成 applied 之后，单独为这一条明细代建
// 一张「27发票收集」，预填只含这一条明细的名称、资金来源与转账截图。
//
// 只对新采购生效：purchase_sync.created_at 不早于 purchase_to_invoice.per_item_since 的采购
// 才走这里；更早的采购仍走 flowregister.go 的 maybeCreateInvoiceForPurchase（一采购一张）。
//
// 幂等：每个明细一条 invoice_item 留痕（migrations/0016），已有发票单就跳过；
// 代建时的 UUID 用「采购实例号-I<序号>」，同一明细重复代建会被飞书以 60012 拒绝。
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/feishu"
	"github.com/coffee/finance-router/internal/store"
)

// usePerItemInvoice 判断某采购是否走"一明细一发票单"口径。
//
// 采购还没写入本地库（首次处理、尚未 UpsertPurchase）时按"现在"算，即视为新采购。
// 未配置 per_item_since 时一律返回 false（整个口径关闭）。
func usePerItemInvoice(ctx context.Context, cfg *config.Config, db *store.DB, purchaseCode string) bool {
	since, ok := cfg.PerItemInvoiceSince()
	if !ok {
		return false
	}
	if db == nil || purchaseCode == "" {
		return !time.Now().Before(since)
	}
	prev, found, err := db.GetPurchase(ctx, purchaseCode)
	if err != nil || !found {
		return !time.Now().Before(since)
	}
	created, err := time.Parse(time.RFC3339, prev.CreatedAt)
	if err != nil {
		return false // 留痕时间读不出来 → 保守地走旧口径
	}
	return !created.Before(since)
}

// usePerPurchaseRegister 判断某采购是否走"一采购一张流水登记单 + 直接开发票"口径
// （2026-11-30 用户定，见 config flow_register.per_purchase_since）。
//
// 采购还没写入本地库（首次处理）时按"现在"算；已处理的按 purchase_sync.created_at
// 判断 —— 在途的旧采购（早于生效时间）继续走旧口径，跑到一半不会被切成新口径。
func usePerPurchaseRegister(ctx context.Context, cfg *config.Config, db *store.DB, purchaseCode string) bool {
	since, ok := cfg.PerPurchaseRegisterSince()
	if !ok {
		return false
	}
	if db == nil || purchaseCode == "" {
		return !time.Now().Before(since)
	}
	prev, found, err := db.GetPurchase(ctx, purchaseCode)
	if err != nil || !found {
		return !time.Now().Before(since)
	}
	created, err := time.Parse(time.RFC3339, prev.CreatedAt)
	if err != nil {
		return false // 留痕时间读不出来 → 保守走旧口径
	}
	return !created.Before(since)
}

// maybeCreateInvoices 是开票的统一入口：新采购按明细开，老采购按整单开。
func maybeCreateInvoices(ctx context.Context, cfg *config.Config, client *feishu.Client,
	db *store.DB, purchaseCode string) error {
	return maybeCreateInvoicesWith(ctx, cfg, client, db, purchaseCode, invoiceBuildOpts{})
}

// maybeCreateInvoicesWith 是带附加选项的版本（目前只有"拒绝后重开"用）。
func maybeCreateInvoicesWith(ctx context.Context, cfg *config.Config, client *feishu.Client,
	db *store.DB, purchaseCode string, opts invoiceBuildOpts) error {
	// ★ 2026-11-30 新口径：采购通过就开票、不等流水登记 → 补开/重开也直接按明细开。
	if usePerPurchaseRegister(ctx, cfg, db, purchaseCode) {
		return createDirectInvoicesForPurchase(ctx, cfg, client, db, purchaseCode, opts)
	}
	if usePerItemInvoice(ctx, cfg, db, purchaseCode) {
		return maybeCreateInvoicesPerItem(ctx, cfg, client, db, purchaseCode, opts)
	}
	return maybeCreateInvoiceForPurchase(ctx, cfg, client, db, purchaseCode, opts)
}

// createDirectInvoicesForPurchase 给"直接开票"口径的采购补开/重开每个明细的发票单。
//
// 与旧口径的区别：不看流水登记状态（发票单在采购通过时就该有了），只按本地
// purchase_sync 的流水行 + invoice_item 留痕判断"哪条明细还缺票"。
func createDirectInvoicesForPurchase(ctx context.Context, cfg *config.Config, client *feishu.Client,
	db *store.DB, purchaseCode string, opts invoiceBuildOpts) error {

	prev, ok, err := db.GetPurchase(ctx, purchaseCode)
	if err != nil {
		return err
	}
	if !ok || prev == nil {
		return nil // 不是本服务写的采购，不掺和
	}
	if prev.DraftState == "voided" {
		fmt.Printf("  ⊘ 采购 %s 已被级联作废 → 不再开票\n", short(purchaseCode))
		return nil
	}
	inv, ok := cfg.ApprovalByRole(config.RoleInvoiceCollect)
	if !ok || inv.Code == "" {
		return fmt.Errorf("配置里没有 role=invoice_collect 的审批")
	}
	det, _, err := client.GetInstanceDetail(ctx, purchaseCode)
	if err != nil {
		return fmt.Errorf("读采购实例 %s: %w", short(purchaseCode), err)
	}
	info, err := parsePurchase(det)
	if err != nil {
		return err
	}
	deptByName, _ := loadDepts(ctx, client, db, cfg)
	// 「是否走流动资金」= 是 → 发票单「资金来源」预填流动资金（用户 2026-11-30 口径）。
	return createItemInvoicesNoRegister(ctx, cfg, client, db, deptByName, info,
		prev.LedgerRecordIDs, "是", opts)
}

// RecreateInvoiceAfterReject 审批人**拒绝**一张发票单后的自动补位：
// 按当前口径重新代建一张（同一张采购/明细的新单，退回到申请人）并私信他。
//
// 为什么要做（2026-11-23 用户口径）：自动退回改成"挂着等审批人"之后，审批人点「拒绝」
// 就是唯一的"要发起人整改"路径；如果拒绝后不重开，这张票就永远没了，还要人工补开。
// 重开用**被拒实例的短 code**当幂等键后缀：飞书 UUID 在拒绝后仍被占用，同键会 60012；
// 同一张被拒的单因此只会重开一次（事件重放也安全：重开后 invoice_item 已有新 code，会跳过）。
func RecreateInvoiceAfterReject(ctx context.Context, cfg *config.Config, purchaseCode, rejectedInvoiceCode string) error {
	if cfg == nil || purchaseCode == "" || rejectedInvoiceCode == "" {
		return nil
	}
	db, err := store.Open(cfg.Paths.DB)
	if err != nil {
		return fmt.Errorf("打开本地库失败: %w", err)
	}
	defer db.Close()
	prev, ok, err := db.GetPurchase(ctx, purchaseCode)
	if err != nil {
		return err
	}
	if !ok || prev == nil {
		return nil
	}
	if prev.DraftState == "voided" {
		fmt.Printf("  ⊘ 采购 %s 已被级联作废 → 拒绝后不再重开票\n", short(purchaseCode))
		return nil
	}
	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)
	opts := invoiceBuildOpts{
		KeySuffix: "-R" + short(rejectedInvoiceCode),
		Note: "⚠ 上一张发票单被审批人拒绝，已按原采购信息重新创建一张；\n" +
			"请按审批意见修改后提交（不要用「再次提交」，那会另开新单）。",
	}
	fmt.Printf("  ↻ 采购 %s 的发票单被拒（%s）→ 按当前口径重开一张\n",
		short(purchaseCode), short(rejectedInvoiceCode))
	if err := maybeCreateInvoicesWith(ctx, cfg, client, db, purchaseCode, opts); err != nil {
		return fmt.Errorf("重开发票单失败: %w", err)
	}
	if _, aerr := db.AppendAuditNote(ctx, "system", fmt.Sprintf(
		"审批人拒绝发票单 %s → 已为采购 %s 自动重开", rejectedInvoiceCode, purchaseCode)); aerr != nil {
		fmt.Printf("    ⚠ 写链说明失败（不影响重开）: %v\n", aerr)
	}
	return nil
}

// scopeInfoToItem 把采购信息收窄到第 idx 条明细（从 1 起）。纯函数，便于单测。
//
// 收窄后 Items 只剩这一条，名称、图片等都只跟它走；采购级字段（提交人、项目组、类别）保留。
// idx 越界返回 (nil,false)。
func scopeInfoToItem(info *purchaseInfo, idx int, fundSource string) (*purchaseInfo, bool) {
	if info == nil || idx < 1 || idx > len(info.Items) {
		return nil, false
	}
	one := *info
	one.Items = []purchaseItem{info.Items[idx-1]}
	one.LedgerFundSource = fundSource
	return &one, true
}

// registerFundAndShots 读一张流水登记单的「金额来源 / 是否走流动资金」与转账截图
// （截图转存为审批附件）。code 为空（没有登记单，例如无登记人的老流程）返回空。
// 读取失败只告警、不中断开票。
func registerFundAndShots(ctx context.Context, cfg *config.Config, client *feishu.Client,
	code string) (source, workingCapital string, shots []string) {
	if code == "" {
		return "", "", nil
	}
	rdet, _, err := client.GetInstanceDetail(ctx, code)
	if err != nil {
		fmt.Printf("  ⚠ 读登记单 %s 失败（少一张付款截图）: %v\n", short(code), err)
		return "", "", nil
	}
	rws, err := feishu.ParseForm(rdet.Form)
	if err != nil {
		return "", "", nil
	}
	rff := parseFlowForm(cfg, rws)
	var toks []string
	for i, u := range rff.Screenshots {
		tok, err := downloadAndUploadApprovalFile(ctx, client, u,
			fmt.Sprintf("付款截图-%s-%d", short(code), i+1))
		if err != nil {
			fmt.Printf("  ⚠ 付款截图转审批文件失败: %v\n", err)
			continue
		}
		toks = append(toks, tok)
	}
	return rff.Source, rff.WorkingCapital, toks
}

// invoiceBuildOpts 是"代建发票单"的附加选项 —— 目前只有一种用法：
// 审批人拒绝后**重开**一张（幂等键要换、私信要说清"这是重开的"）。
type invoiceBuildOpts struct {
	// KeySuffix 追加到幂等键后面：飞书的 UUID 幂等键在实例被拒绝后**仍然占着**，
	// 同一个键再建会被 60012 拒绝。用被拒实例的短 code 当后缀 → 同一张被拒的单只重开一次。
	KeySuffix string
	// Note 拼进给申请人的私信（重开时说清原因）。
	Note string
}

// invoiceIdemKey 组装飞书建单幂等键：<base><suffix>。纯函数，便于回归测试。
func invoiceIdemKey(base, suffix string) string {
	if suffix == "" {
		return base
	}
	return base + suffix
}

// deriveItemIndex 从采购的流水行顺序还原"这是第几条明细"（1 起）。
//
// 为什么需要：2026-11-06 之前建的「27-流水登记」留痕里没有序号（item_index=0），
// 后来"登记 applied"那次 upsert 又会把它刷成 0。老单没有序号就不能走
// "一明细一发票单"（判据 item_index>0）→ 发票单永远不建。
// purchase_sync.ledger_record_ids 是**按明细顺序**记的，用来还原序号是确定的。
func deriveItemIndex(ctx context.Context, db *store.DB, purchaseCode, ledgerRecordID string) int {
	if db == nil || purchaseCode == "" || ledgerRecordID == "" {
		return 0
	}
	p, ok, err := db.GetPurchase(ctx, purchaseCode)
	if err != nil || !ok || p == nil {
		return 0
	}
	return indexOfLedgerID(p.LedgerRecordIDs, ledgerRecordID)
}

// indexOfLedgerID 在"按明细顺序"的流水行列表里找某行是第几条（1 起；找不到 0）。
// 纯函数，单独拎出来便于回归测试。
func indexOfLedgerID(ids []string, ledgerRecordID string) int {
	if ledgerRecordID == "" {
		return 0
	}
	for i, id := range ids {
		if id == ledgerRecordID {
			return i + 1
		}
	}
	return 0
}

// maybeCreateInvoicesPerItem 为该采购每个**已登记完成**（flow_register=applied）且还没有
// 发票单的明细，各代建一张发票单。已经代建过的明细跳过。
func maybeCreateInvoicesPerItem(ctx context.Context, cfg *config.Config, client *feishu.Client,
	db *store.DB, purchaseCode string, opts invoiceBuildOpts) error {

	prev, ok, err := db.GetPurchase(ctx, purchaseCode)
	if err != nil {
		return err
	}
	if !ok {
		return nil // 不是本服务写的采购（人工录的），不掺和
	}
	if prev.DraftState == "voided" {
		fmt.Printf("  ⊘ 采购 %s 已被级联作废 → 不再开票\n", short(purchaseCode))
		return nil
	}
	inv, ok := cfg.ApprovalByRole(config.RoleInvoiceCollect)
	if !ok || inv.Code == "" {
		return fmt.Errorf("配置里没有 role=invoice_collect 的审批")
	}
	regs, err := db.FlowRegistersOfPurchase(ctx, purchaseCode)
	if err != nil {
		return err
	}

	var info *purchaseInfo
	var deptByName map[string]string
	var errs []error
	for _, r := range regs {
		if r.State != store.FlowRegisterApplied {
			continue // 还没登记完的明细，不开
		}
		if r.ItemIndex <= 0 {
			// 老登记单没有序号（或曾被刷成 0）→ 按采购的流水行顺序还原并落库。
			if idx := deriveItemIndex(ctx, db, purchaseCode, r.LedgerRecordID); idx > 0 {
				r.ItemIndex = idx
				if err := db.UpsertFlowRegister(ctx, r); err != nil {
					fmt.Printf("  ⚠ 登记单 %s 的明细序号落库失败（继续开票）: %v\n",
						short(r.InstanceCode), err)
				}
				fmt.Printf("  · 登记单 %s 补上明细序号 = %d（按采购流水行顺序）\n",
					short(r.InstanceCode), idx)
			} else {
				continue // 自建登记单（无采购来源）→ 不开票
			}
		}
		existing, found, err := db.GetInvoiceItem(ctx, purchaseCode, r.ItemIndex)
		if err != nil {
			return err
		}
		if found && existing.InvoiceInstanceCode != "" {
			fmt.Printf("  = 明细 %d 的发票单已代建过（%s），跳过\n", r.ItemIndex, short(existing.InvoiceInstanceCode))
			continue
		}
		if info == nil {
			det, _, err := client.GetInstanceDetail(ctx, purchaseCode)
			if err != nil {
				return fmt.Errorf("读采购实例 %s: %w", short(purchaseCode), err)
			}
			if info, err = parsePurchase(det); err != nil {
				return err
			}
			deptByName, _ = loadDepts(ctx, client, db, cfg)
		}
		if err := createItemInvoice(ctx, cfg, client, db, deptByName, inv.Code, info, r, opts); err != nil {
			errs = append(errs, fmt.Errorf("明细 %d: %w", r.ItemIndex, err))
		}
	}
	return errors.Join(errs...)
}

// createItemInvoicesNoRegister 不依赖流水登记，直接为每个明细各代建一张发票单。
//
// 两条路都会走到这里：
//   - flow_register.mode=off（没有流水登记这一步）；
//   - 2026-11-30 新口径：采购通过就开票（流水登记只有一张、且不挡住开票）。
//
// capital 是「是否走流动资金」：传「是」→ 发票单「资金来源」预填流动资金
// （用户 2026-11-30：一律走流动资金）；空串 = 不预填。没有转账截图（付款记录不填）。
func createItemInvoicesNoRegister(ctx context.Context, cfg *config.Config, client *feishu.Client,
	db *store.DB, deptByName map[string]string, info *purchaseInfo, ledgerIDs []string,
	capital string, opts invoiceBuildOpts) error {

	inv, ok := cfg.ApprovalByRole(config.RoleInvoiceCollect)
	if !ok || inv.Code == "" {
		return fmt.Errorf("配置里没有 role=invoice_collect 的审批")
	}
	var errs []error
	for i := range info.Items {
		idx := i + 1
		existing, found, err := db.GetInvoiceItem(ctx, info.InstanceCode, idx)
		if err != nil {
			return err
		}
		if found && existing.InvoiceInstanceCode != "" {
			fmt.Printf("  = 明细 %d 的发票单已代建过（%s），跳过\n", idx, short(existing.InvoiceInstanceCode))
			continue
		}
		reg := store.FlowRegisterSync{
			PurchaseInstanceCode: info.InstanceCode,
			LedgerRecordID:       ledgerRecordIDAt(ledgerIDs, i),
			ItemIndex:            idx,
		}
		if err := createItemInvoiceWith(ctx, cfg, client, db, deptByName, inv.Code, info, reg,
			"", capital, nil, opts); err != nil {
			errs = append(errs, fmt.Errorf("明细 %d: %w", idx, err))
		}
	}
	return errors.Join(errs...)
}

// createItemInvoice 为一个已登记完成的明细代建发票单：读它的登记单（金额来源、转账截图）后
// 调用 createItemInvoiceWith。
func createItemInvoice(ctx context.Context, cfg *config.Config, client *feishu.Client,
	db *store.DB, deptByName map[string]string, invoiceApproval string,
	info *purchaseInfo, reg store.FlowRegisterSync, opts invoiceBuildOpts) error {

	fund, capital, shots := registerFundAndShots(ctx, cfg, client, reg.InstanceCode)
	return createItemInvoiceWith(ctx, cfg, client, db, deptByName, invoiceApproval, info, reg, fund, capital, shots, opts)
}

// createItemInvoiceWith 是代建一个明细发票单的公共部分：收窄信息、建单、退回发起人、留痕、通知。
func createItemInvoiceWith(ctx context.Context, cfg *config.Config, client *feishu.Client,
	db *store.DB, deptByName map[string]string, invoiceApproval string,
	info *purchaseInfo, reg store.FlowRegisterSync, fund, capital string, shots []string,
	opts invoiceBuildOpts) error {

	one, ok := scopeInfoToItem(info, reg.ItemIndex, fund)
	if !ok {
		return fmt.Errorf("采购 %s 没有第 %d 条明细", short(info.InstanceCode), reg.ItemIndex)
	}
	// 「是否走流动资金」→ 发票单「资金来源」（是→流动资金；否→留空）。
	one.WorkingCapital = capital
	key := invoiceIdemKey(fmt.Sprintf("%s-I%d", info.InstanceCode, reg.ItemIndex), opts.KeySuffix)
	invoiceCode, err := createInvoiceDraftWithKey(ctx, cfg, client, db, deptByName,
		invoiceApproval, one, shots, key)
	base := store.InvoiceItemSync{
		PurchaseInstanceCode: info.InstanceCode,
		ItemIndex:            reg.ItemIndex,
		LedgerRecordID:       reg.LedgerRecordID,
		InvoiceInstanceCode:  invoiceCode,
	}
	if err != nil {
		base.State, base.LastError = "failed", err.Error()
		_ = db.UpsertInvoiceItem(ctx, base)
		return fmt.Errorf("代建发票单失败: %w", err)
	}
	base.State = "awaiting_applicant"
	if err := db.UpsertInvoiceItem(ctx, base); err != nil {
		fmt.Printf("  ⚠ 明细 %d 的发票单本地留痕失败（发票单已建 %s）: %v\n",
			reg.ItemIndex, short(invoiceCode), err)
	}
	fmt.Printf("  ✓ 明细 %d 已代建发票单 %s 并退回发起人\n", reg.ItemIndex, short(invoiceCode))
	// 发票单一建出来就把单号关联进流水行「🔗 关联发票任务」（超链接列，见 ledgerinvoice.go）。
	// 这时候单号已经确定，不用等申请人提交/审批 —— 关联的是"这张任务单"，不是"票收齐没有"。
	if lerr := writeLedgerInvoiceTaskLink(ctx, cfg, client, invoiceCode, reg.LedgerRecordID); lerr != nil {
		fmt.Printf("  ⚠ 写流水行「关联发票任务」失败（可跑 ledger-invoice 补）: %v\n", lerr)
	}
	_ = notifyApplicant(ctx, cfg, client, one, invoiceCode, opts.Note)
	return nil
}

// itemInvoicesAllAwaiting 判断采购的每个明细是否都已经有一张待提交的发票单（用于重跑时整单跳过）。
func itemInvoicesAllAwaiting(ctx context.Context, db *store.DB, purchaseCode string, total int) bool {
	if total == 0 {
		return false
	}
	items, err := db.InvoiceItemsOfPurchase(ctx, purchaseCode)
	if err != nil {
		return false
	}
	n := 0
	for _, it := range items {
		if it.InvoiceInstanceCode != "" && it.State == "awaiting_applicant" {
			n++
		}
	}
	return n == total
}

// MissingInvoiceOptions 是「补开漏掉的发票单」任务的入参。
type MissingInvoiceOptions struct {
	CfgPath string
	// DryRun 为真时只打印"哪些采购该开票、开了几条"，不写任何东西、不发通知。
	DryRun bool
	// Only 是采购实例 code 白名单；非空时只处理这些采购。
	Only []string
}

// BackfillMissingInvoices 给「流水登记已经完成、但发票单没建出来」的采购补开票。
//
// 为什么会有漏（2026-11-23 用户报「关联人没收到发票单」）：
// 「一明细一发票单」的判据是 flow_register.item_index > 0；但 2026-11-06 之前建的
// 登记单留痕里没有序号，且"登记 applied"那次 upsert 以前会把它刷成 0 →
// 判据永远不成立，登记完成后**一张发票单都不建**（invoice_item 表 0 行就是这个证据）。
// 现在：① 代码里补了序号还原；② store 层加了"序号不许被 0 覆盖"的护栏；
// ③ 这个任务负责把已经漏掉的补出来（按新/老口径自动分流，见 maybeCreateInvoices）。
//
// 幂等：已开过票的明细跳过（invoice_item / purchase_sync.invoice_instance_code）；
// 没登记完的采购走 maybeCreateInvoices 自己的"暂不开票"判据，不会提前开。
func BackfillMissingInvoices(ctx context.Context, opts MissingInvoiceOptions) error {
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

	only := map[string]bool{}
	for _, x := range opts.Only {
		if x = strings.TrimSpace(x); x != "" {
			only[x] = true
		}
	}
	purchases, err := db.AllPurchases(ctx)
	if err != nil {
		return fmt.Errorf("读采购留痕失败: %w", err)
	}
	fmt.Printf("补开漏掉的发票单：本地库 %d 笔采购\n", len(purchases))
	if opts.DryRun {
		fmt.Println("（dry-run：只打印计划，不建单、不发通知）")
	}

	var checked, ready, skipped, failed int
	for _, pur := range purchases {
		code := pur.PurchaseInstanceCode
		if len(only) > 0 && !only[code] {
			continue
		}
		if pur.DraftState == "voided" || pur.InvoiceInstanceCode != "" {
			continue // 作废的、老口径已开过票的，跳过
		}
		checked++
		// ★ 2026-11-30 直接开票口径：不依赖流水登记状态，按明细幂等补开。
		if usePerPurchaseRegister(ctx, cfg, db, code) {
			if opts.DryRun {
				fmt.Printf("  · %s：直接开票口径 → 对每个明细幂等补开（dry-run）\n", short(code))
				ready++
				continue
			}
			if err := maybeCreateInvoices(ctx, cfg, client, db, code); err != nil {
				fmt.Printf("  ✗ %s 补开票失败: %v\n", short(code), err)
				failed++
				continue
			}
			ready++
			continue
		}
		regs, rerr := db.FlowRegistersOfPurchase(ctx, code)
		if rerr != nil {
			fmt.Printf("  ✗ %s 读登记留痕失败: %v\n", short(code), rerr)
			failed++
			continue
		}
		applied := 0
		for _, r := range regs {
			if r.State == store.FlowRegisterApplied {
				applied++
			}
		}
		if applied == 0 {
			continue // 还没登记完 → 现在不该开票
		}
		items, _ := db.InvoiceItemsOfPurchase(ctx, code)
		opened := 0
		for _, it := range items {
			if it.InvoiceInstanceCode != "" {
				opened++
			}
		}
		if opened >= applied {
			skipped++
			continue
		}
		if opts.DryRun {
			day := pur.CreatedAt
			if len(day) > 10 {
				day = day[:10]
			}
			fmt.Printf("  · %s 创建 %s：已登记 %d 条、已开票 %d 条 → 待开 %d 条\n",
				short(code), day, applied, opened, applied-opened)
			ready++
			continue
		}
		if err := maybeCreateInvoices(ctx, cfg, client, db, code); err != nil {
			fmt.Printf("  ✗ %s 补开票失败: %v\n", short(code), err)
			failed++
			continue
		}
		ready++
		fmt.Printf("  ✓ 采购 %s 已按口径补开票（已登记 %d 条）\n", short(code), applied)
	}

	fmt.Printf("\n汇总：检查 %d 笔，需补开 %d 笔，已有票跳过 %d 笔，失败 %d 笔\n",
		checked, ready, skipped, failed)
	if opts.DryRun {
		fmt.Println("（dry-run：没有建单；去掉 -task-dry 才会真跑）")
	}
	return nil
}
