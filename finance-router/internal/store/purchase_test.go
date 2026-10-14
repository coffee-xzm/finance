package store

import (
	"context"
	"testing"
)

func TestPurchaseSyncRoundTrip(t *testing.T) {
	db := newTestDB(t)
	defer db.Close()
	ctx := context.Background()

	// 不存在时返回 (nil,false,nil)
	if p, ok, err := db.GetPurchase(ctx, "NOPE"); err != nil || ok || p != nil {
		t.Fatalf("不存在的采购应返回 nil,false,nil；得到 %+v ok=%v err=%v", p, ok, err)
	}

	p := PurchaseSync{
		PurchaseInstanceCode: "P-1",
		ApprovalCode:         "CODE-P",
		ApplicantUserID:      "u1",
		PurchaseStatus:       "APPROVED",
		ProjectGroup:         "重装组",
		MirrorRecordID:       "rec1",
		LedgerRecordIDs:      []string{"recA", "recB"},
		InvoiceInstanceCode:  "INV-1",
		DraftState:           "awaiting_applicant",
	}
	if err := db.UpsertPurchase(ctx, p); err != nil {
		t.Fatalf("写入失败: %v", err)
	}

	got, ok, err := db.GetPurchase(ctx, "P-1")
	if err != nil || !ok {
		t.Fatalf("读回失败: ok=%v err=%v", ok, err)
	}
	if len(got.LedgerRecordIDs) != 2 || got.LedgerRecordIDs[0] != "recA" {
		t.Errorf("流水行 id 未正确往返: %+v", got.LedgerRecordIDs)
	}
	if got.ProjectGroup != "重装组" || got.DraftState != "awaiting_applicant" {
		t.Errorf("字段未正确往返: %+v", got)
	}

	// 发票反查（P5 用）
	byInv, ok, err := db.PurchaseByInvoice(ctx, "INV-1")
	if err != nil || !ok || byInv.PurchaseInstanceCode != "P-1" {
		t.Fatalf("按发票反查失败: %+v ok=%v err=%v", byInv, ok, err)
	}

	// 允许部分更新（草稿状态）
	if err := db.SetPurchaseDraft(ctx, "P-1", "submitted", ""); err != nil {
		t.Fatalf("更新草稿状态失败: %v", err)
	}
	got2, _, _ := db.GetPurchase(ctx, "P-1")
	if got2.DraftState != "submitted" {
		t.Errorf("草稿状态未更新: %+v", got2)
	}

	// upsert 第二次应覆盖而不是报主键冲突
	p.DraftState = "failed"
	p.LastError = "boom"
	if err := db.UpsertPurchase(ctx, p); err != nil {
		t.Fatalf("二次 upsert 失败: %v", err)
	}
	got3, _, _ := db.GetPurchase(ctx, "P-1")
	if got3.DraftState != "failed" || got3.LastError != "boom" {
		t.Errorf("upsert 未覆盖: %+v", got3)
	}
}

// ★ 回归：发票单被撤回/拒绝后，采购那侧的"已开过票"锚点必须能清掉。
//
// 不清的后果（实测）：purchase_sync.invoice_instance_code 一直留着，
// 流水登记全部完成后 maybeCreateInvoiceForPurchase 只会说"发票单已代建过，跳过"，
// 这张采购再也开不出票。
func TestClearInvoiceLink(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	if err := db.UpsertPurchase(ctx, PurchaseSync{
		PurchaseInstanceCode: "P-1", PurchaseStatus: "APPROVED",
		LedgerRecordIDs: []string{"L1", "L2"}, InvoiceInstanceCode: "INV-1",
		DraftState: "awaiting_applicant",
	}); err != nil {
		t.Fatalf("写采购留痕失败: %v", err)
	}
	if p, ok, _ := db.PurchaseByInvoice(ctx, "INV-1"); !ok || p.PurchaseInstanceCode != "P-1" {
		t.Fatalf("反查失败: %+v ok=%v", p, ok)
	}

	n, err := db.ClearInvoiceLink(ctx, "INV-1")
	if err != nil {
		t.Fatalf("清关联失败: %v", err)
	}
	if n != 1 {
		t.Fatalf("应清掉 1 行，实际 %d", n)
	}
	if _, ok, _ := db.PurchaseByInvoice(ctx, "INV-1"); ok {
		t.Error("清完还反查得到该发票单")
	}
	p, ok, err := db.GetPurchase(ctx, "P-1")
	if err != nil || !ok {
		t.Fatalf("采购记录不该被删: %v ok=%v", err, ok)
	}
	if p.InvoiceInstanceCode != "" {
		t.Errorf("发票单关联应清空，实际 %q", p.InvoiceInstanceCode)
	}
	if len(p.LedgerRecordIDs) != 2 {
		t.Errorf("其它字段不该被改：%v", p.LedgerRecordIDs)
	}

	// 幂等：再清一次不该报错、也不该影响别的行
	if n, err := db.ClearInvoiceLink(ctx, "INV-1"); err != nil || n != 0 {
		t.Errorf("重复清除应为 0 行且无错，得到 %d/%v", n, err)
	}
}
