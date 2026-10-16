package pipeline

import (
	"encoding/json"
	"testing"

	"github.com/coffee/finance-router/internal/store"
)

// TestRowsAllCleanLocally 钉住"自动通过"的判据：只看**本地算出来的行**。
//
// 为什么要有这个测试：2026-10-16 之前判据是读多维表格的「核对结果」列，于是
// "人把某行改成一致"或"人把存疑行删掉"都能让这单变成全绿（钱就出去了）。
// 现在闸门只吃 planRows 的产物，表里怎么写都不影响。
func TestRowsAllCleanLocally(t *testing.T) {
	// ① 全一致 → 放行
	if ok, bad := rowsAllCleanLocally([]plannedRow{{Verdict: "一致"}, {Verdict: "一致"}}); !ok {
		t.Errorf("全一致应放行，实际拦住（%s）", bad)
	}
	// ② 有一行存疑 → 拦住，并报出是哪一行
	ok, bad := rowsAllCleanLocally([]plannedRow{{Verdict: "一致"}, {Verdict: "存疑"}})
	if ok {
		t.Error("有存疑行不该放行")
	}
	if bad != "存疑" {
		t.Errorf("应报出拦住的那行判定，实际 %q", bad)
	}
	// ③ 判定一致但带 problem（例如"有单据没配上"）→ 也拦住
	if ok, _ := rowsAllCleanLocally([]plannedRow{{Verdict: "一致", Problem: "有 1 份单据没配上"}}); ok {
		t.Error("带 problem 的行不该放行")
	}
	// ④ 一行都没有 → 不放行（空不等于干净）
	if ok, _ := rowsAllCleanLocally(nil); ok {
		t.Error("没有行时不该放行")
	}
}

// TestSelectArchiveRows 钉住"归档"的开关：只看本地库判定为「已通过」的实例。
//
// 场景就是那个洞：审批还在审批中，人先在表里把「人工审核」勾成通过 ——
// 这一行**不该**被搬进「报销整合」。
func TestSelectArchiveRows(t *testing.T) {
	approved := map[string]bool{"INST-OK": true}
	all := []existingRow{
		// 审批中，但人在表里勾了通过 → 不归档
		{RecordID: "rec-pending", Code: "INST-RUNNING", Review: "通过"},
		// 本地已通过、未归档 → 归档
		{RecordID: "rec-ok", Code: "INST-OK", Review: "待审"},
		// 本地已通过但已归档过 → 跳过（幂等）
		{RecordID: "rec-done", Code: "INST-OK", Archived: true},
		// 本地库里根本没有这单（多出来的人手行）→ 不归档
		{RecordID: "rec-stray", Code: "INST-UNKNOWN", Review: "通过"},
	}
	got, skipped := selectArchiveRows(all, approved)
	if len(got) != 1 || got[0].RecordID != "rec-ok" {
		t.Fatalf("只该归档 rec-ok，实际 %#v", got)
	}
	if skipped != 2 {
		t.Errorf("跳过的非已通过行应为 2（INST-RUNNING / INST-UNKNOWN），实际 %d", skipped)
	}
}

// TestBoolCell 复选框解析：飞书给 JSON true/false；空值/其他形态一律当没勾
// （读不出来时宁可重复归档一次由「来源行」兜住，也不要漏归档）。
func TestBoolCell(t *testing.T) {
	cases := map[string]bool{
		"true": true, "false": false, "": false, "null": false, `"true"`: false,
	}
	for raw, want := range cases {
		if got := boolCell(json.RawMessage(raw)); got != want {
			t.Errorf("boolCell(%q) = %v，want %v", raw, got, want)
		}
	}
}

// 声明假警报的两条判据：时间在 cutoff 之前 + 改动是"表示形态"的。
func TestEnvelopeChangesAndSetCompare(t *testing.T) {
	// 表示形态误判：Old/New 里带 JSON 信封
	flip := []store.ReviewFieldChange{{
		Field: "关联采购审批号",
		Old:   `[{"text":"202610130011","type":"text"}]`,
		New:   `{"link":"http://202610130011","text":"202610130011","type":"url"}`,
	}}
	if !envelopeChanges(flip) {
		t.Error("带 text/link 信封的改动应判为表示形态误判")
	}
	// 真的人工改动：旧值 → 新值，没有信封
	real := []store.ReviewFieldChange{{Field: "核对结果", Old: "存疑", New: "一致"}}
	if envelopeChanges(real) {
		t.Error("普通的旧值→新值不该被判成表示形态误判")
	}
	// 混合：只要有一处没信封就不算
	mixed := append(append([]store.ReviewFieldChange{}, flip...), real...)
	if envelopeChanges(mixed) {
		t.Error("含普通改动的批次不该整批判为误判")
	}

	if !sameStringSet([]string{"b", "a"}, []string{"a", "b"}) {
		t.Error("同一集合（顺序不同）应相等")
	}
	if sameStringSet([]string{"a"}, []string{"a", "b"}) || sameStringSet(nil, nil) {
		t.Error("集合不同或都为空时不该相等")
	}
}
