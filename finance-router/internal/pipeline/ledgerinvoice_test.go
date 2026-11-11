package pipeline

import (
	"encoding/json"
	"testing"
)

// TestPlanLedgerInvoiceLinks 钉住「🔗 关联发票任务」写单号的纪律：
// 关联与「发票收集进度」无关（待办的行也写）；格子里已有单号就不再动（幂等/不覆盖人填的）；
// 一行多张发票单时合并成 `单号1、单号2`；表里没有的行不猜。
func TestPlanLedgerInvoiceLinks(t *testing.T) {
	byID := map[string]ledgerRowView{
		"r-empty": {RecordID: "r-empty", Progress: "已通过"},
		"r-same": {RecordID: "r-same", Progress: "已通过",
			InvoiceTask: json.RawMessage(`{"link":"https://applink/x","text":"202609300005"}`)},
		"r-two":   {RecordID: "r-two", Progress: "已通过"},
		"r-todo":  {RecordID: "r-todo", Progress: "待办"},
		"r-blank": {RecordID: "r-blank", Progress: ""},
	}
	desired := map[string][]ledgerInvoiceLink{
		"r-empty": {{Serial: "202609300001", Applink: "https://applink/1", Code: "AAA"}},
		"r-same":  {{Serial: "202609300005", Applink: "https://applink/2", Code: "BBB"}},
		"r-two": {
			{Serial: "202609300006", Applink: "https://applink/3", Code: "CCC"},
			{Serial: "202609300007", Applink: "https://applink/4", Code: "DDD"},
			{Serial: "202609300006", Applink: "https://applink/3", Code: "CCC"}, // 同一张单重复 → 去重
		},
		"r-todo":    {{Serial: "202609300008", Applink: "https://applink/5", Code: "EEE"}},
		"r-blank":   {{Serial: "202609300009", Applink: "https://applink/6", Code: "FFF"}},
		"r-missing": {{Serial: "202609300010", Applink: "https://applink/7", Code: "GGG"}},
	}

	writes, skipped := planLedgerInvoiceLinks(desired, byID)

	if skipped != 1 {
		t.Errorf("已有单号应跳过 1 行，实际 %d", skipped)
	}
	// r-empty / r-two / r-todo / r-blank 都要写（待办不影响"关联"）
	if len(writes) != 4 {
		t.Fatalf("该写 4 行，实际 %d：%+v", len(writes), writes)
	}
	byRow := map[string]ledgerInvoiceWrite{}
	for _, w := range writes {
		byRow[w.RowID] = w
	}
	if w := byRow["r-empty"]; w.Text != "202609300001" || w.Link != "https://applink/1" {
		t.Errorf("r-empty 应写单号+深链，实际 %+v", w)
	}
	if w := byRow["r-two"]; w.Text != "202609300006、202609300007" || w.Link != "https://applink/3" {
		t.Errorf("r-two 应合并两个单号、链接取第一张，实际 %+v", w)
	}
	if w := byRow["r-todo"]; w.Text != "202609300008" {
		t.Errorf("待办的行也要写（关联≠收齐），实际 %+v", w)
	}
	if _, ok := byRow["r-same"]; ok {
		t.Error("r-same 已有单号，不该再写")
	}
}
