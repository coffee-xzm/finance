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

// maybeCreateInvoices 是开票的统一入口：新采购按明细开，老采购按整单开。
func maybeCreateInvoices(ctx context.Context, cfg *config.Config, client *feishu.Client,
	db *store.DB, purchaseCode string) error {
	if usePerItemInvoice(ctx, cfg, db, purchaseCode) {
		return maybeCreateInvoicesPerItem(ctx, cfg, client, db, purchaseCode)
	}
	return maybeCreateInvoiceForPurchase(ctx, cfg, client, db, purchaseCode)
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

// registerFundAndShots 读一张流水登记单的金额来源与转账截图（转存为审批附件）。
// code 为空（没有登记单，例如无登记人的老流程）返回空。读取失败只告警、不中断开票。
func registerFundAndShots(ctx context.Context, cfg *config.Config, client *feishu.Client,
	code string) (string, []string) {
	if code == "" {
		return "", nil
	}
	rdet, _, err := client.GetInstanceDetail(ctx, code)
	if err != nil {
		fmt.Printf("  ⚠ 读登记单 %s 失败（少一张付款截图）: %v\n", short(code), err)
		return "", nil
	}
	rws, err := feishu.ParseForm(rdet.Form)
	if err != nil {
		return "", nil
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
	return rff.Source, toks
}

// maybeCreateInvoicesPerItem 为该采购每个**已登记完成**（flow_register=applied）且还没有
// 发票单的明细，各代建一张发票单。已经代建过的明细跳过。
func maybeCreateInvoicesPerItem(ctx context.Context, cfg *config.Config, client *feishu.Client,
	db *store.DB, purchaseCode string) error {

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
		if r.ItemIndex <= 0 || r.State != store.FlowRegisterApplied {
			continue // 自建登记单（无采购序号）或还没登记完的明细，不开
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
		if err := createItemInvoice(ctx, cfg, client, db, deptByName, inv.Code, info, r); err != nil {
			errs = append(errs, fmt.Errorf("明细 %d: %w", r.ItemIndex, err))
		}
	}
	return errors.Join(errs...)
}

// createItemInvoicesNoRegister 给没有流水登记单的新采购（登记人未配置或 disabled），
// 每个明细各代建一张发票单。没有登记单，所以没有转账截图，金额来源留空。
func createItemInvoicesNoRegister(ctx context.Context, cfg *config.Config, client *feishu.Client,
	db *store.DB, deptByName map[string]string, info *purchaseInfo, ledgerIDs []string) error {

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
		if err := createItemInvoiceWith(ctx, cfg, client, db, deptByName, inv.Code, info, reg, "", nil); err != nil {
			errs = append(errs, fmt.Errorf("明细 %d: %w", idx, err))
		}
	}
	return errors.Join(errs...)
}

// createItemInvoice 为一个已登记完成的明细代建发票单：读它的登记单（金额来源、转账截图）后
// 调用 createItemInvoiceWith。
func createItemInvoice(ctx context.Context, cfg *config.Config, client *feishu.Client,
	db *store.DB, deptByName map[string]string, invoiceApproval string,
	info *purchaseInfo, reg store.FlowRegisterSync) error {

	fund, shots := registerFundAndShots(ctx, cfg, client, reg.InstanceCode)
	return createItemInvoiceWith(ctx, cfg, client, db, deptByName, invoiceApproval, info, reg, fund, shots)
}

// createItemInvoiceWith 是代建一个明细发票单的公共部分：收窄信息、建单、退回发起人、留痕、通知。
func createItemInvoiceWith(ctx context.Context, cfg *config.Config, client *feishu.Client,
	db *store.DB, deptByName map[string]string, invoiceApproval string,
	info *purchaseInfo, reg store.FlowRegisterSync, fund string, shots []string) error {

	one, ok := scopeInfoToItem(info, reg.ItemIndex, fund)
	if !ok {
		return fmt.Errorf("采购 %s 没有第 %d 条明细", short(info.InstanceCode), reg.ItemIndex)
	}
	key := fmt.Sprintf("%s-I%d", info.InstanceCode, reg.ItemIndex)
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
	_ = notifyApplicant(ctx, cfg, client, one, invoiceCode)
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
