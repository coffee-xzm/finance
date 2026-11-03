package pipeline

import (
	"testing"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/store"
)

// TestPlanCascade 锁住「任一阶段作废 → 整条链路一起作废」的成员清单。
//
// 一条链路 = 采购 → N 张流水登记 → N 张发票收集（一明细一张）或 1 张（老口径）。
// 作废谁，就要把**其余**成员撤回；作废那个自己不在撤回列表里（它已经作废了）。
func TestPlanCascade(t *testing.T) {
	p := &store.PurchaseSync{
		PurchaseInstanceCode: "P",
		InvoiceInstanceCode:  "I",
		FlowRegisterCodes:    []string{"R1", "R2", "R1", ""}, // 有重复/空，要清掉
	}
	regs := []store.FlowRegisterSync{
		{InstanceCode: "R1", PurchaseInstanceCode: "P"},
		{InstanceCode: "R2", PurchaseInstanceCode: "P"},
	}

	codes := func(ms []CascadeMember) map[string]bool {
		m := map[string]bool{}
		for _, x := range ms {
			m[x.Code] = true
		}
		return m
	}

	// ① 作废采购 → 撤回发票 + 两张登记
	pl := planCascade(config.RolePurchase, "P", p, regs, nil)
	if pl.Purchase != "P" || len(pl.Invoices) != 1 || pl.Invoices[0] != "I" || len(pl.Registers) != 2 {
		t.Fatalf("链路成员不对: %+v", pl)
	}
	got := codes(pl.Members())
	if len(got) != 3 || !got["I"] || !got["R1"] || !got["R2"] || got["P"] {
		t.Errorf("作废采购时应撤回 发票+两张登记（不含自己），实际 %v", got)
	}

	// ② 作废一张登记 → 撤回采购 + 另一张登记 + 发票
	pl = planCascade(config.RoleLedgerRegister, "R1", p, regs, nil)
	got = codes(pl.Members())
	if !got["P"] || !got["R2"] || !got["I"] || got["R1"] || len(got) != 3 {
		t.Errorf("作废登记单时应撤回 采购+另一张登记+发票，实际 %v", got)
	}

	// ③ 作废发票 → 撤回采购 + 两张登记
	pl = planCascade(config.RoleInvoiceCollect, "I", p, regs, nil)
	got = codes(pl.Members())
	if !got["P"] || !got["R1"] || !got["R2"] || got["I"] || len(got) != 3 {
		t.Errorf("作废发票时应撤回 采购+两张登记，实际 %v", got)
	}

	// ④ 自建发票单（没有采购链路）→ 没有别的成员可撤
	pl = planCascade(config.RoleInvoiceCollect, "SELF", nil, nil, nil)
	if len(pl.Members()) != 0 || pl.Purchase != "" || len(pl.Invoices) != 0 {
		t.Errorf("自建单不该扯出别人的链路: %+v", pl)
	}

	// ⑤ 链路里还没有发票（还没开票）→ 只撤登记
	noInv := &store.PurchaseSync{PurchaseInstanceCode: "P2", FlowRegisterCodes: []string{"R9"}}
	pl = planCascade(config.RolePurchase, "P2", noInv, nil, nil)
	got = codes(pl.Members())
	if len(got) != 1 || !got["R9"] {
		t.Errorf("还没有发票时只该撤回登记单，实际 %v", got)
	}
}

// TestPlanCascadePerItemInvoices 一明细一张发票单：作废采购要撤回**每一张**明细发票单；
// 作废其中一张发票单，撤回的是采购 + 其余发票单，不包括它自己。
func TestPlanCascadePerItemInvoices(t *testing.T) {
	p := &store.PurchaseSync{PurchaseInstanceCode: "P"}
	regs := []store.FlowRegisterSync{
		{InstanceCode: "R1", PurchaseInstanceCode: "P"},
		{InstanceCode: "R2", PurchaseInstanceCode: "P"},
		{InstanceCode: "R3", PurchaseInstanceCode: "P"},
	}
	invs := []string{"I1", "I2", "I3", "I2"} // 有重复，要去重

	pl := planCascade(config.RolePurchase, "P", p, regs, invs)
	if len(pl.Invoices) != 3 {
		t.Fatalf("应有 3 张发票单（去重后），实际 %v", pl.Invoices)
	}
	got := map[string]bool{}
	for _, m := range pl.Members() {
		got[m.Code] = true
	}
	for _, want := range []string{"I1", "I2", "I3", "R1", "R2", "R3"} {
		if !got[want] {
			t.Errorf("作废采购时应撤回 %s，实际 %v", want, got)
		}
	}

	pl = planCascade(config.RoleInvoiceCollect, "I2", p, regs, invs)
	got = map[string]bool{}
	for _, m := range pl.Members() {
		got[m.Code] = true
	}
	if got["I2"] || !got["I1"] || !got["I3"] || !got["P"] {
		t.Errorf("作废 I2 时应撤回 I1、I3、采购，且不含 I2，实际 %v", got)
	}
}

// TestRoleLabel 日志里用的中文名。
func TestRoleLabel(t *testing.T) {
	cases := map[string]string{
		config.RolePurchase:       "采购",
		config.RoleLedgerRegister: "流水登记",
		config.RoleInvoiceCollect: "发票收集",
		"unknown":                 "unknown",
	}
	for role, want := range cases {
		if got := roleLabel(role); got != want {
			t.Errorf("roleLabel(%q) = %q, want %q", role, got, want)
		}
	}
}
