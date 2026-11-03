package store

import (
	"context"
	"testing"
)

// TestInvoiceItemPerItemLinks 一明细一张发票单：每个明细独立留痕，能从发票单反查到明细与采购，
// 清关联只影响那一个明细。
func TestInvoiceItemPerItemLinks(t *testing.T) {
	db := newTestDB(t)
	defer db.Close()
	ctx := context.Background()

	if err := db.UpsertPurchase(ctx, PurchaseSync{
		PurchaseInstanceCode: "P-9", LedgerRecordIDs: []string{"L1", "L2"},
	}); err != nil {
		t.Fatal(err)
	}
	for i, inv := range []string{"INV-A", "INV-B"} {
		if err := db.UpsertInvoiceItem(ctx, InvoiceItemSync{
			PurchaseInstanceCode: "P-9", ItemIndex: i + 1,
			LedgerRecordID: []string{"L1", "L2"}[i], InvoiceInstanceCode: inv,
			State: "awaiting_applicant",
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 反查：发票单 → 明细 → 它的流水行
	it, ok, err := db.InvoiceItemByInvoice(ctx, "INV-B")
	if err != nil || !ok || it.ItemIndex != 2 || it.LedgerRecordID != "L2" {
		t.Fatalf("INV-B 应对应明细 2 / L2，实际 %+v ok=%v err=%v", it, ok, err)
	}

	// 从发票单经 PurchaseByInvoice 也能回到采购
	if p, ok, _ := db.PurchaseByInvoice(ctx, "INV-A"); !ok || p.PurchaseInstanceCode != "P-9" {
		t.Errorf("明细发票单应能反查到采购 P-9，实际 %+v ok=%v", p, ok)
	}

	// 两张发票单都在采购名下
	codes, err := db.InvoiceCodesOfPurchase(ctx, "P-9")
	if err != nil || len(codes) != 2 {
		t.Fatalf("采购应列出 2 张发票单，实际 %v err=%v", codes, err)
	}

	// 撤回 INV-A：只清它的明细关联，INV-B 不受影响
	if n, err := db.ClearInvoiceLink(ctx, "INV-A"); err != nil || n != 1 {
		t.Fatalf("清 INV-A 应影响 1 行，实际 %d err=%v", n, err)
	}
	if _, ok, _ := db.InvoiceItemByInvoice(ctx, "INV-A"); ok {
		t.Errorf("INV-A 清关联后不应再能反查")
	}
	if _, ok, _ := db.InvoiceItemByInvoice(ctx, "INV-B"); !ok {
		t.Errorf("INV-B 不应受影响")
	}
	codes, _ = db.InvoiceCodesOfPurchase(ctx, "P-9")
	if len(codes) != 1 || codes[0] != "INV-B" {
		t.Errorf("清关联后采购只剩 INV-B，实际 %v", codes)
	}

	// 明细留痕可以按 (采购, 序号) 读回，状态与流水行不丢
	got, ok, err := db.GetInvoiceItem(ctx, "P-9", 1)
	if err != nil || !ok || got.InvoiceInstanceCode != "" || got.LedgerRecordID != "L1" {
		t.Errorf("明细 1 清关联后应保留流水行 L1 且发票为空，实际 %+v ok=%v err=%v", got, ok, err)
	}
}

// TestInvoiceItemFallbackPriority 老口径（purchase_sync.invoice_instance_code）仍然优先可查，
// 明细口径只在老口径查不到时兜底。
func TestInvoiceItemLegacyStillWorks(t *testing.T) {
	db := newTestDB(t)
	defer db.Close()
	ctx := context.Background()

	if err := db.UpsertPurchase(ctx, PurchaseSync{
		PurchaseInstanceCode: "P-old", InvoiceInstanceCode: "INV-OLD",
	}); err != nil {
		t.Fatal(err)
	}
	if p, ok, _ := db.PurchaseByInvoice(ctx, "INV-OLD"); !ok || p.PurchaseInstanceCode != "P-old" {
		t.Fatalf("老口径发票单应照常反查，实际 %+v ok=%v", p, ok)
	}
	if n, err := db.ClearInvoiceLink(ctx, "INV-OLD"); err != nil || n != 1 {
		t.Errorf("老口径清关联应影响 1 行，实际 %d err=%v", n, err)
	}
}
