package store

import (
	"context"
	"testing"
)

// TestUpsertFlowRegisterKeepsItemIndex 钉住 2026-11-23 的线上事故：
// 「流水登记 applied」那次 upsert 漏传 ItemIndex，把建单时写好的序号刷成 0 →
// 「一明细一发票单」的判据 item_index>0 不成立 → 登记完成后一张发票单都不建。
// 护栏：序号**永远不许被 0 覆盖**（要改序号只能传 >0）。
func TestUpsertFlowRegisterKeepsItemIndex(t *testing.T) {
	db := newTestDB(t)
	defer db.Close()
	ctx := context.Background()

	if err := db.UpsertFlowRegister(ctx, FlowRegisterSync{
		InstanceCode: "REG-1", PurchaseInstanceCode: "P-1",
		LedgerRecordID: "L-2", ItemIndex: 2, State: FlowRegisterAwaiting,
	}); err != nil {
		t.Fatal(err)
	}

	// 模拟"登记 applied"那次 upsert：不带 ItemIndex（零值）
	if err := db.UpsertFlowRegister(ctx, FlowRegisterSync{
		InstanceCode: "REG-1", PurchaseInstanceCode: "P-1",
		LedgerRecordID: "L-2", State: FlowRegisterApplied,
	}); err != nil {
		t.Fatal(err)
	}

	got, ok, err := db.GetFlowRegister(ctx, "REG-1")
	if err != nil || !ok {
		t.Fatalf("读留痕失败 ok=%v err=%v", ok, err)
	}
	if got.ItemIndex != 2 {
		t.Errorf("序号被 0 覆盖了：期望 2，实际 %d（会造成整条开票链路失效）", got.ItemIndex)
	}
	if got.State != FlowRegisterApplied {
		t.Errorf("状态应更新为 applied，实际 %q", got.State)
	}

	// 调用方确实算出了新序号时仍要能改
	if err := db.UpsertFlowRegister(ctx, FlowRegisterSync{
		InstanceCode: "REG-1", PurchaseInstanceCode: "P-1",
		LedgerRecordID: "L-3", ItemIndex: 3, State: FlowRegisterApplied,
	}); err != nil {
		t.Fatal(err)
	}
	got, _, _ = db.GetFlowRegister(ctx, "REG-1")
	if got.ItemIndex != 3 || got.LedgerRecordID != "L-3" {
		t.Errorf("显式传序号时应更新，实际 %+v", got)
	}
}
