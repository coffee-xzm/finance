package pipeline

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/coffee/finance-router/internal/feishu"
)

// 按采购申请编号命中——最可靠的一条路（文字常常是"查看采购审批"，编号在链接里）。
func TestPickLedgerPayRowByPurchaseNo(t *testing.T) {
	rows := []ledgerPayRow{
		{RecordID: "ledger-a", Apply: "202608210001 <link>", Group: "宣管组", AmountCent: 6000},
		{RecordID: "ledger-b", Apply: "查看采购审批 https://x/instanceId%3DAAA-1", Group: "宣管组", AmountCent: 6000},
	}
	got, why, ok := pickLedgerPayRow(rows, "202608210001", "宣管组", 6000)
	if !ok || got.RecordID != "ledger-a" {
		t.Fatalf("应按申请编号命中 ledger-a，得到 %+v ok=%v", got, ok)
	}
	if why == "" {
		t.Error("应说明怎么找到的")
	}
}

// 申请编号对不上（含"查看采购审批"这种链接文字）→ 退到 项目组+金额 唯一命中。
func TestPickLedgerPayRowByGroupAmount(t *testing.T) {
	rows := []ledgerPayRow{
		{RecordID: "ledger-a", Apply: "查看采购审批 https://x/instanceId%3DAAA-1", Group: "机械组", AmountCent: 16600},
		{RecordID: "ledger-b", Apply: "查看采购审批 https://x/instanceId%3DBBB-1", Group: "机械组", AmountCent: 96000},
	}
	got, why, ok := pickLedgerPayRow(rows, "查看采购审批", "机械组", 16600)
	if !ok || got.RecordID != "ledger-a" {
		t.Fatalf("应按 项目组+金额 命中 ledger-a，得到 %+v ok=%v", got, ok)
	}
	if why == "" {
		t.Error("应说明怎么找到的")
	}
}

// 同组同金额有两笔 → **不猜**（宁可空着，也不能把别人的转账截图挂上去）。
func TestPickLedgerPayRowAmbiguous(t *testing.T) {
	rows := []ledgerPayRow{
		{RecordID: "l1", Group: "机械组", AmountCent: 16600},
		{RecordID: "l2", Group: "机械组", AmountCent: 16600},
	}
	if _, _, ok := pickLedgerPayRow(rows, "202608210001", "机械组", 16600); ok {
		t.Fatal("同组同金额两笔时不该猜")
	}
}

// 金额或组缺失 → 不猜。
func TestPickLedgerPayRowNoKey(t *testing.T) {
	rows := []ledgerPayRow{{RecordID: "l1", Group: "机械组", AmountCent: 16600}}
	if _, _, ok := pickLedgerPayRow(rows, "", "", 0); ok {
		t.Fatal("没有申请编号、又没有金额/组时不该猜")
	}
}

func TestSameGroupName(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"机械组", "机械组", true},
		{"硬件", "硬件组", true},
		{"机械组", "飞镖组", false},
		{"", "机械组", false},
	}
	for _, c := range cases {
		if got := sameGroupName(c.a, c.b); got != c.want {
			t.Errorf("sameGroupName(%q,%q)=%v，期望 %v", c.a, c.b, got, c.want)
		}
	}
}

// 收支表的字段形态很多：数字、文本、公式（{"type":2,"value":[166]})、链接对象。
func TestCellCentAndText(t *testing.T) {
	cases := []struct {
		raw  string
		cent int64
	}{
		{`166`, 16600},
		{`"166.00"`, 16600},
		{`{"type":2,"value":[166]}`, 16600},
		{`[{"text":"810"}]`, 81000},
		{`null`, 0},
		{`""`, 0},
	}
	for _, c := range cases {
		if got := cellCent(json.RawMessage(c.raw)); got != c.cent {
			t.Errorf("cellCent(%s)=%d，期望 %d", c.raw, got, c.cent)
		}
	}

	if got := cellFirstText(json.RawMessage(`[{"text":"机械组"}]`)); got != "机械组" {
		t.Errorf("cellFirstText 文本形态 = %q", got)
	}
	if got := cellFirstText(json.RawMessage(`{"text":"机械组","link":"https://x"}`)); got != "机械组" {
		t.Errorf("cellFirstText 链接形态应取显示文字，得到 %q", got)
	}
	// 链接在 URL 里的采购编号要能被搜到
	got := fieldTextAndLink(json.RawMessage(`{"text":"查看采购审批","link":"https://x/instanceId%3D202608210001"}`))
	if got == "" || !strings.Contains(got, "202608210001") {
		t.Errorf("fieldTextAndLink 应把链接也带上，得到 %q", got)
	}
}

// 附件单元格解析（付款/收款截图）。
func TestParseScreenshotCell(t *testing.T) {
	cell := json.RawMessage(`[{"file_token":"tok1","name":"转账截图-1.jpg","size":123}]`)
	got, err := feishu.ParseAttachmentCell(cell)
	if err != nil || len(got) != 1 || got[0].FileToken != "tok1" {
		t.Fatalf("解析附件单元格得到 %+v err=%v", got, err)
	}
	if a, _ := feishu.ParseAttachmentCell(json.RawMessage(`null`)); len(a) != 0 {
		t.Errorf("空单元格应解析成 0 个，得到 %d", len(a))
	}
}

// 老师垫付：钱不是报销人付的 → 连流水侧也别补（与 extract.go 的抽取口径一致）。
func TestSkipPaymentByFundSource(t *testing.T) {
	if !skipPaymentByFundSource("老师垫付") || !skipPaymentByFundSource("指导老师垫付") {
		t.Error("老师垫付/指导老师垫付 应当跳过付款记录")
	}
	if skipPaymentByFundSource("流动资金") || skipPaymentByFundSource("个人") || skipPaymentByFundSource("") {
		t.Error("流动资金/个人/空 不该跳过（流动资金只是「不需要」，有人传就留）")
	}
}
