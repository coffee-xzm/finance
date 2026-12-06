package pipeline

import (
	"strings"
	"testing"
	"time"

	"github.com/coffee/finance-router/internal/config"
)

// purchase_register_test 锁住 2026-11-30 的口径：
//   - 一笔采购只建一张「27-流水登记」，金额 = 所有明细之和；
//   - 该登记单通过后只回写**共有信息**（是否走流动资金/金额去向/截图/日期），
//     **绝不覆盖各行自己的金额与备注**。

func TestPurchaseRegisterTotalAndForm(t *testing.T) {
	cfg := flowCfg()
	info := &purchaseInfo{
		ProjectName: "测试项目",
		Items: []purchaseItem{
			{Name: "同步带", Amount: 10.5},
			{Name: "轴承", Amount: 20},
		},
	}
	if got := purchaseRegisterTotal(info); got != 30.5 {
		t.Fatalf("合计 = %v, want 30.5", got)
	}
	now := time.Date(2026, 12, 6, 18, 30, 0, 0, time.Local)
	form, notes := buildPurchaseRegisterForm(cfg, info, 30.5, now)

	byID := map[string]any{}
	for _, f := range form {
		if id, ok := f["id"].(string); ok {
			byID[id] = f["value"]
		}
	}
	if v, ok := byID[cfg.Control(config.RoleLedgerRegister, "kind")]; !ok ||
		v != cfg.OptionValue(config.RoleLedgerRegister, "类型", "支出") {
		t.Errorf("类型应预填「支出」的选项 value，实际 %v", byID)
	}
	if v, ok := byID[cfg.Control(config.RoleLedgerRegister, "expense_amount")]; !ok || v != 30.5 {
		t.Errorf("支出金额应预填合计 30.5，实际 %v", byID)
	}
	// 2026-12-06 新预填：类型/是否走流动资金/金额去向/日期，提交后守卫按这几项校验。
	for field, wantText := range map[string]string{
		"是否走流动资金": "是",
		"金额去向":    "物资购买",
	} {
		key := map[string]string{"是否走流动资金": "working_capital", "金额去向": "destination"}[field]
		id := cfg.Control(config.RoleLedgerRegister, key)
		want := cfg.OptionValue(config.RoleLedgerRegister, field, wantText)
		if v, ok := byID[id]; !ok || v != want {
			t.Errorf("%s应预填「%s」的选项 value，实际 %v", field, wantText, byID)
		}
	}
	if v, ok := byID[cfg.Control(config.RoleLedgerRegister, "date")]; !ok ||
		v != now.Format(time.RFC3339) {
		t.Errorf("转账日期应预填建单当天 %s，实际 %v", now.Format(time.RFC3339), byID)
	}
	note, _ := byID[cfg.Control(config.RoleLedgerRegister, "note")].(string)
	if !strings.Contains(note, "测试项目") || !strings.Contains(note, "30.50") ||
		!strings.Contains(note, "2 项明细") {
		t.Errorf("备注应写 项目名+明细条数+合计，实际 %q（notes=%v）", note, notes)
	}

	// 项目名为空时也要有能认出来的备注（不能是空串）。
	info2 := &purchaseInfo{Items: []purchaseItem{{Amount: 5}}}
	if got := purchaseRegisterNote(info2, 5); got == "" || !strings.Contains(got, "1 项明细") {
		t.Errorf("项目名为空时备注 = %q", got)
	}
}

func TestApplyDirectLedgerDefaults(t *testing.T) {
	cfg := flowCfg()
	f := map[string]any{}
	applyDirectLedgerDefaults(cfg, f)
	if got := f[cfg.Field("ledger", "working_capital")]; got != "是" {
		t.Errorf("是否走流动资金 = %v, want 是", got)
	}
	if got := f[cfg.Field("ledger", "amount_dest")]; got != "物资购买" {
		t.Errorf("金额去向 = %v, want 物资购买", got)
	}
}

// TestLedgerSharedFieldsDoesNotTouchPerItem 是这次改造最关键的一条：
// 整采购登记单的金额是**合计**，一旦被当成行金额写下去，每行都会变成总额。
func TestLedgerSharedFieldsDoesNotTouchPerItem(t *testing.T) {
	cfg := flowCfg()
	ff := &flowForm{
		Kind:           "支出",
		DateMS:         1764500000000,
		Destination:    "物资购买",
		WorkingCapital: "是",
		InstanceCode:   "REG-ALL",
	}
	f := ledgerSharedFields(cfg, ff, nil)

	for _, k := range []string{"amount", "note", "subject", "group"} {
		if _, ok := f[cfg.Field("ledger", k)]; ok {
			t.Errorf("整采购回写不能碰「%s」（金额/备注/科目/项目组都是逐明细的）",
				cfg.Field("ledger", k))
		}
	}
	if got := f[cfg.Field("ledger", "working_capital")]; got != "是" {
		t.Errorf("是否走流动资金 = %v", got)
	}
	if got := f[cfg.Field("ledger", "amount_dest")]; got != "物资购买" {
		t.Errorf("金额去向 = %v", got)
	}
	if _, ok := f[cfg.Field("ledger", "flow_id")]; !ok {
		t.Error("每行都要指向这张登记单（流水审批ID）")
	}
	if got := f[cfg.Field("ledger", "occurred_at")]; got != int64(1764500000000) {
		t.Errorf("发生日期 = %v", got)
	}

	// 登记单没填「是否走流动资金」时不动原值（采购通过时默认写的是「是」）。
	ff2 := &flowForm{Kind: "支出", InstanceCode: "REG-ALL"}
	f2 := ledgerSharedFields(cfg, ff2, nil)
	if _, ok := f2[cfg.Field("ledger", "working_capital")]; ok {
		t.Error("登记单没填时不该覆盖是否走流动资金")
	}
}
