package pipeline

import (
	"strings"
	"testing"

	"github.com/coffee/finance-router/internal/feishu"
)

// TestParsePurchaseMultiOrder 锁住 2026-10-22 新控件「是否有多张订单」的解析
// + 它与「费用明细」条数的一致性判断（不一致 → 提交时打回）。
//
// 口径：本系统"一条明细 = 一个订单"（一条明细一行流水、一张商品图片、一张登记单），
// 所以「是否有多张订单」必须等于"明细条数 > 1"。
func TestParsePurchaseMultiOrder(t *testing.T) {
	// ① 选「是」+ 两条明细 → 一致，不告警
	twoItemsYes := `[
	  {"id":"w1","name":"所属项目组","type":"radioV2","value":"哨兵组"},
	  {"id":"w2","name":"采购类别","type":"radioV2","value":"机械成品件"},
	  {"id":"w3","name":"是否有多张订单","type":"radioV2","value":"是"},
	  {"id":"w5","name":"费用明细","type":"fieldList","value":[[
	     {"id":"a","name":"名称（标注数量，如：轴承*3）","type":"input","value":"2006 摩擦轮"},
	     {"id":"b","name":"金额（总价）","type":"amount","value":105}
	  ],[
	     {"id":"a","name":"名称（标注数量，如：轴承*3）","type":"input","value":"运费"},
	     {"id":"b","name":"金额（总价）","type":"amount","value":8}
	  ]]}
	]`
	info, err := parsePurchase(&feishu.InstanceDetail{InstanceCode: "C-1", Status: "PENDING", Form: twoItemsYes})
	if err != nil {
		t.Fatalf("parsePurchase 失败: %v", err)
	}
	if info.MultiOrder != "是" {
		t.Errorf("「是否有多张订单」= %q，应为「是」", info.MultiOrder)
	}
	if len(info.Items) != 2 {
		t.Fatalf("明细条数 = %d，应为 2", len(info.Items))
	}
	if got := CheckMultiOrderMismatch(info); got != "" {
		t.Errorf("「是」+ 2 条明细应一致，实际被判不符：%s", got)
	}

	// ② 选「否」但填了两条明细 → 不符，说明里要点出「应选是」
	info.MultiOrder = "否"
	got := CheckMultiOrderMismatch(info)
	if got == "" || !strings.Contains(got, "是") || !strings.Contains(got, "2 条") {
		t.Errorf("「否」+ 2 条明细应判不符且说清怎么改，实际 %q", got)
	}

	// ③ 选「是」但只有一条明细 → 不符
	info.Items = info.Items[:1]
	info.MultiOrder = "是"
	got = CheckMultiOrderMismatch(info)
	if got == "" || !strings.Contains(got, "只有 1 条") {
		t.Errorf("「是」+ 1 条明细应判不符，实际 %q", got)
	}

	// ④ 老实例（没有这个控件）→ 不参与判断（不能把历史单判成错）
	info.MultiOrder = ""
	if got := CheckMultiOrderMismatch(info); got != "" {
		t.Errorf("老单没有该控件时不该判，实际 %q", got)
	}

	// ⑤ 明细读不出来 → 不在这里判
	if got := CheckMultiOrderMismatch(&purchaseInfo{MultiOrder: "是"}); got != "" {
		t.Errorf("没有明细时不该判，实际 %q", got)
	}
}

// TestCheckPurchaseForm 一次说清全部问题（图片多张 + 订单选项不符）。
func TestCheckPurchaseForm(t *testing.T) {
	info := &purchaseInfo{
		MultiOrder: "否", // 与下面 2 条明细矛盾
		Items: []purchaseItem{
			{Name: "轴承", Images: []string{"u1"}},
			{Name: "运费", Images: []string{"u1", "u2"}}, // 两张图
		},
	}
	problems := CheckPurchaseForm(info)
	if len(problems) != 2 {
		t.Fatalf("应报 2 处问题，得到 %d：%v", len(problems), problems)
	}
	joined := strings.Join(problems, " / ")
	if !strings.Contains(joined, "运费") || !strings.Contains(joined, "只能填 1 张") {
		t.Errorf("图片问题没说到点子上：%v", problems)
	}
	if !strings.Contains(joined, "多张订单") {
		t.Errorf("订单选项问题没说到点子上：%v", problems)
	}

	// 合规的单 → 没有任何问题
	ok := &purchaseInfo{
		MultiOrder: "否",
		Items:      []purchaseItem{{Name: "轴承", Images: []string{"u1"}}},
	}
	if got := CheckPurchaseForm(ok); len(got) != 0 {
		t.Errorf("合规的单不该报问题：%v", got)
	}
}
