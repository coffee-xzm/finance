package pipeline

import (
	"testing"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/store"
)

// TestPlanCascade 锁住「任一阶段作废 → 整条链路一起作废」的成员清单。
//
// 一条链路 = 采购 → N 张流水登记 → 1 张发票收集。作废谁，就要把**其余**成员撤回；
// 作废那个自己不在撤回列表里（它已经作废了）。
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
	pl := planCascade(config.RolePurchase, "P", p, regs)
	if pl.Purchase != "P" || pl.Invoice != "I" || len(pl.Registers) != 2 {
		t.Fatalf("链路成员不对: %+v", pl)
	}
	got := codes(pl.Members())
	if len(got) != 3 || !got["I"] || !got["R1"] || !got["R2"] || got["P"] {
		t.Errorf("作废采购时应撤回 发票+两张登记（不含自己），实际 %v", got)
	}

	// ② 作废一张登记 → 撤回采购 + 另一张登记 + 发票
	pl = planCascade(config.RoleLedgerRegister, "R1", p, regs)
	got = codes(pl.Members())
	if !got["P"] || !got["R2"] || !got["I"] || got["R1"] || len(got) != 3 {
		t.Errorf("作废登记单时应撤回 采购+另一张登记+发票，实际 %v", got)
	}

	// ③ 作废发票 → 撤回采购 + 两张登记
	pl = planCascade(config.RoleInvoiceCollect, "I", p, regs)
	got = codes(pl.Members())
	if !got["P"] || !got["R1"] || !got["R2"] || got["I"] || len(got) != 3 {
		t.Errorf("作废发票时应撤回 采购+两张登记，实际 %v", got)
	}

	// ④ 自建发票单（没有采购链路）→ 没有别的成员可撤
	pl = planCascade(config.RoleInvoiceCollect, "SELF", nil, nil)
	if len(pl.Members()) != 0 || pl.Purchase != "" || pl.Invoice != "" {
		t.Errorf("自建单不该扯出别人的链路: %+v", pl)
	}

	// ⑤ 链路里还没有发票（还没开票）→ 只撤登记
	noInv := &store.PurchaseSync{PurchaseInstanceCode: "P2", FlowRegisterCodes: []string{"R9"}}
	pl = planCascade(config.RolePurchase, "P2", noInv, nil)
	got = codes(pl.Members())
	if len(got) != 1 || !got["R9"] {
		t.Errorf("还没有发票时只该撤回登记单，实际 %v", got)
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
