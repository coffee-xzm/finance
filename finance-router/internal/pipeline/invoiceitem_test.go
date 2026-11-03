package pipeline

import (
	"context"
	"testing"
	"time"

	"github.com/coffee/finance-router/internal/config"
)

// TestScopeInfoToItem 收窄后只剩这一条明细，采购级字段保留，资金来源取登记单的值。
func TestScopeInfoToItem(t *testing.T) {
	info := &purchaseInfo{
		InstanceCode: "P-1",
		ApplicantID:  "u1",
		ProjectGroup: "重装组",
		Items: []purchaseItem{
			{Name: "显示器"},
			{Name: "键盘"},
			{Name: "鼠标"},
		},
	}

	one, ok := scopeInfoToItem(info, 2, "自有资金")
	if !ok {
		t.Fatal("第 2 条明细应存在")
	}
	if len(one.Items) != 1 || one.Items[0].Name != "键盘" {
		t.Errorf("应只剩「键盘」，实际 %+v", one.Items)
	}
	if one.ApplicantID != "u1" || one.ProjectGroup != "重装组" || one.InstanceCode != "P-1" {
		t.Errorf("采购级字段应保留，实际 %+v", one)
	}
	if one.LedgerFundSource != "自有资金" {
		t.Errorf("资金来源应取登记单的值，实际 %q", one.LedgerFundSource)
	}
	// 原始信息不被改动
	if len(info.Items) != 3 {
		t.Errorf("收窄不应修改原始采购信息")
	}

	if _, ok := scopeInfoToItem(info, 0, ""); ok {
		t.Errorf("序号 0 应越界")
	}
	if _, ok := scopeInfoToItem(info, 4, ""); ok {
		t.Errorf("序号 4 应越界")
	}
}

// TestUsePerItemInvoiceCutover 只有 per_item_since 之后（且未配置时整体关闭）才走明细口径。
func TestUsePerItemInvoiceCutover(t *testing.T) {
	ctx := context.Background()
	withSince := func(s string) *config.Config {
		c := &config.Config{}
		c.Dict.PurchaseToInvoice.PerItemSince = s
		return c
	}

	if usePerItemInvoice(ctx, withSince(""), nil, "P") {
		t.Errorf("未配置 per_item_since 时应关闭明细口径")
	}
	past := time.Now().Add(-24 * time.Hour).Format(time.RFC3339)
	if !usePerItemInvoice(ctx, withSince(past), nil, "P") {
		t.Errorf("生效时间在过去，新采购应走明细口径")
	}
	future := time.Now().Add(24 * time.Hour).Format(time.RFC3339)
	if usePerItemInvoice(ctx, withSince(future), nil, "P") {
		t.Errorf("生效时间在将来，当前采购不应走明细口径")
	}
	if usePerItemInvoice(ctx, withSince("不是时间"), nil, "P") {
		t.Errorf("格式错误应视为关闭")
	}
}
