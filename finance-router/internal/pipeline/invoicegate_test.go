package pipeline

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/store"
)

// ★ 回归：**登记单只代建出来、登记人一张都没提交时，绝不能开票**。
//
// 实测事故（2026-10-14，采购 402453A8，3 条明细）：
//
//	3 张登记单刚代建出来，登记人只提交了第 3 张，日志就写「已代建发票单
//	… （3/3 行流水已登记）」—— 因为旧判据看流水行的「流水审批ID」非空，
//	而那一列是**代建登记单时就写上去的**（见 createFlowRegisterDraft）。
//
// 用户口径：「他对应的多个流水审批单都填完后，再生成一个发票审批」。
func TestAllLedgerRowsRegisteredWaitsForRealRegistrations(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("建库失败: %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	ledger := []string{"L1", "L2", "L3"}
	codes := []string{"R1", "R2", "R3"}
	if err := db.UpsertPurchase(ctx, store.PurchaseSync{
		PurchaseInstanceCode: "P-1", PurchaseStatus: "APPROVED",
		LedgerRecordIDs: ledger, FlowRegisterCodes: codes,
	}); err != nil {
		t.Fatalf("写采购留痕失败: %v", err)
	}
	for i, code := range codes {
		if err := db.UpsertFlowRegister(ctx, store.FlowRegisterSync{
			InstanceCode: code, PurchaseInstanceCode: "P-1",
			LedgerRecordID: ledger[i], ItemIndex: i + 1,
			State: store.FlowRegisterAwaiting,
		}); err != nil {
			t.Fatalf("写登记留痕失败: %v", err)
		}
	}

	cfg := &config.Config{}
	check := func() (bool, int, int) {
		ready, done, total, err := allLedgerRowsRegistered(ctx, cfg, nil, db, "P-1", "", "", ledger)
		if err != nil {
			t.Fatalf("判定失败: %v", err)
		}
		return ready, done, total
	}

	// ① 三张都只是"已代建" → 不能开票
	if ready, done, total := check(); ready || done != 0 || total != 3 {
		t.Fatalf("只代建了登记单就不能开票：ready=%v done=%d/%d", ready, done, total)
	}

	// ② 提交了第 3 张（实测就是这一张被提交） → 仍然不能开票
	if err := db.UpsertFlowRegister(ctx, store.FlowRegisterSync{
		InstanceCode: "R3", PurchaseInstanceCode: "P-1",
		LedgerRecordID: "L3", ItemIndex: 3, State: store.FlowRegisterApplied,
	}); err != nil {
		t.Fatalf("置 applied 失败: %v", err)
	}
	if ready, done, total := check(); ready || done != 1 || total != 3 {
		t.Fatalf("1/3 登记完不能开票：ready=%v done=%d/%d", ready, done, total)
	}

	// ③ 三张都真的覆盖进流水行 → 这时才开票
	for i, code := range codes {
		if err := db.UpsertFlowRegister(ctx, store.FlowRegisterSync{
			InstanceCode: code, PurchaseInstanceCode: "P-1",
			LedgerRecordID: ledger[i], ItemIndex: i + 1, State: store.FlowRegisterApplied,
		}); err != nil {
			t.Fatalf("置 applied 失败: %v", err)
		}
	}
	if ready, done, total := check(); !ready || done != 3 || total != 3 {
		t.Fatalf("全部登记完应当开票：ready=%v done=%d/%d", ready, done, total)
	}
}

// 登记单数量少于明细数（有明细没建出登记单）→ 也不能开票。
func TestAllLedgerRowsRegisteredNeedsAllItems(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("建库失败: %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	ledger := []string{"L1", "L2", "L3"}
	if err := db.UpsertPurchase(ctx, store.PurchaseSync{
		PurchaseInstanceCode: "P-2", LedgerRecordIDs: ledger,
		FlowRegisterCodes: []string{"R1", "R2"}, // 第 3 条明细的登记单没建出来
	}); err != nil {
		t.Fatalf("写采购留痕失败: %v", err)
	}
	for i, code := range []string{"R1", "R2"} {
		if err := db.UpsertFlowRegister(ctx, store.FlowRegisterSync{
			InstanceCode: code, PurchaseInstanceCode: "P-2",
			LedgerRecordID: ledger[i], ItemIndex: i + 1,
			State: store.FlowRegisterApplied,
		}); err != nil {
			t.Fatalf("写登记留痕失败: %v", err)
		}
	}
	cfg := &config.Config{}
	ready, done, total, err := allLedgerRowsRegistered(ctx, cfg, nil, db, "P-2", "", "", ledger)
	if err != nil {
		t.Fatalf("判定失败: %v", err)
	}
	if ready {
		t.Fatalf("少一张登记单不能开票（done=%d total=%d）", done, total)
	}
}
