package pipeline

import (
	"context"
	"encoding/json"
	"testing"
)

// 附件的 url/tmp_url 每次读都不一样（签名直链，24h 过期）—— 规范化必须把它们丢掉，
// 否则每次对账都会把整行误报成"人工改动"。
func TestNormalizeReviewFieldsIgnoresSignedURL(t *testing.T) {
	a := map[string]json.RawMessage{
		"发票": json.RawMessage(`[{"file_token":"tok1","name":"a.pdf","size":1,"url":"https://x?sig=AAA","tmp_url":"https://x?sig=111"}]`),
	}
	b := map[string]json.RawMessage{
		"发票": json.RawMessage(`[{"file_token":"tok1","name":"a.pdf","size":1,"url":"https://x?sig=BBB","tmp_url":"https://x?sig=222"}]`),
	}
	ha, hb := FieldsHash(NormalizeReviewFields(a)), FieldsHash(NormalizeReviewFields(b))
	if ha != hb {
		t.Fatalf("签名直链变了不该改哈希：%s vs %s", ha, hb)
	}
	// 换一张图（file_token 变）必须变
	c := map[string]json.RawMessage{
		"发票": json.RawMessage(`[{"file_token":"tok2","name":"a.pdf"}]`),
	}
	if FieldsHash(NormalizeReviewFields(c)) == ha {
		t.Fatal("换了附件必须改哈希")
	}
}

// 多张附件的顺序不同 = 同一批图（按 token 排序后一致）。
func TestNormalizeAttachmentsOrderIndependent(t *testing.T) {
	a := map[string]json.RawMessage{"付款记录": json.RawMessage(`[{"file_token":"b"},{"file_token":"a"}]`)}
	b := map[string]json.RawMessage{"付款记录": json.RawMessage(`[{"file_token":"a"},{"file_token":"b"}]`)}
	if FieldsHash(NormalizeReviewFields(a)) != FieldsHash(NormalizeReviewFields(b)) {
		t.Fatal("同一批附件、顺序不同 → 应视为相同")
	}
}

// 逐字段 diff：只报真正变了的列，旧/新值可读。
func TestDiffFields(t *testing.T) {
	oldF := map[string]any{"核对结果": "缺件", "图读金额(元)": float64(701), "发票号码": "26952"}
	newF := map[string]any{"核对结果": "存疑", "图读金额(元)": float64(701), "发票号码": "26952"}
	ch := DiffFields(oldF, newF)
	if len(ch) != 1 || ch[0].Field != "核对结果" {
		t.Fatalf("应只报「核对结果」一处，得到 %+v", ch)
	}
	if ch[0].Old != `"缺件"` || ch[0].New != `"存疑"` {
		t.Fatalf("旧/新值不对：%+v", ch[0])
	}
	// 新增字段也算改动；空值被规范化掉
	ch = DiffFields(map[string]any{}, map[string]any{"审批实例号": "X"})
	if len(ch) != 1 || ch[0].Old != "" {
		t.Fatalf("新增字段应报一处、旧值为空：%+v", ch)
	}
}

// 链接字段（关联采购审批号）现在统一成**文本**：三种形态必须折平成一个值。
func TestNormalizeLinkAndEmpty(t *testing.T) {
	m := NormalizeReviewFields(map[string]json.RawMessage{
		"申请编号": json.RawMessage(`{"link":"https://x/instanceId%3DAAA","text":"202609290001"}`),
		"空列":   json.RawMessage(`{"link":"","text":""}`),
		"空串":   json.RawMessage(`""`),
		"空数组":  json.RawMessage(`[]`),
		"null": json.RawMessage(`null`),
	})
	if _, ok := m["空列"]; ok {
		t.Error("空链接对象应被丢掉")
	}
	if _, ok := m["空串"]; ok {
		t.Error("空串应被丢掉")
	}
	if _, ok := m["空数组"]; ok {
		t.Error("空数组应被丢掉")
	}
	if _, ok := m["null"]; ok {
		t.Error("null 应被丢掉")
	}
	if got, ok := m["申请编号"].(string); !ok || got != "202609290001" {
		t.Fatalf("链接字段应折成文本 202609290001，得到 %#v", m["申请编号"])
	}
}

// 同一格子的三种返回形态必须是**同一个规范化结果**，否则每写一次就误报一次人工改动
// （2026-10-16 实测：服务写一次「关联采购审批号」后飞书改存 URL 对象 → 10 行假警报）。
func TestNormalizeSameValueDifferentShapes(t *testing.T) {
	shapes := []string{
		`"202610130011"`,
		`[{"text":"202610130011","type":"text"}]`,
		`{"link":"http://202610130011","text":"202610130011","type":"url"}`,
	}
	var first map[string]any
	for i, s := range shapes {
		m := NormalizeReviewFields(map[string]json.RawMessage{"关联采购审批号": json.RawMessage(s)})
		if i == 0 {
			first = m
			continue
		}
		if CanonicalJSON(m) != CanonicalJSON(first) {
			t.Errorf("形态 %s 规范化后与第一种不一致：\n  %s\n  %s", s, CanonicalJSON(m), CanonicalJSON(first))
		}
	}
	// 人员字段、多选不能被误当成链接
	p := NormalizeReviewFields(map[string]json.RawMessage{
		"发起人":    json.RawMessage(`[{"id":"ou_x","name":"蔡东旭"}]`),
		"物资所属部门": json.RawMessage(`["飞镖组"]`),
	})
	if _, ok := p["发起人"].([]any); !ok {
		t.Errorf("人员字段不该被折成文本：%#v", p["发起人"])
	}
	if _, ok := p["物资所属部门"].([]any); !ok {
		t.Errorf("多选不该被折成文本：%#v", p["物资所属部门"])
	}
}

// 规范化规则升级后，**老的快照**（按旧规则存的）不能变成人工改动：
// 比较前两边都要过一遍当前规则。
func TestNormalizeParsedFieldsHealsOldSnapshot(t *testing.T) {
	// 旧快照里的形态（array-of-text + 链接对象）
	old := map[string]any{
		"审批实例号":   []any{map[string]any{"text": "51844AA7", "type": "text"}},
		"关联采购审批号": map[string]any{"link": "http://202610130011", "text": "202610130011", "type": "url"},
	}
	// 现在表里读到的形态（同样的值，换了表示）
	cur := NormalizeReviewFields(map[string]json.RawMessage{
		"审批实例号":   json.RawMessage(`"51844AA7"`),
		"关联采购审批号": json.RawMessage(`[{"text":"202610130011","type":"text"}]`),
	})
	changes := DiffFields(NormalizeParsedFields(old), cur)
	if len(changes) != 0 {
		t.Fatalf("同一个值的不同表示不该算改动，得到 %#v", changes)
	}
	if FieldsHash(NormalizeParsedFields(old)) != FieldsHash(cur) {
		t.Error("重新规范化后哈希应一致（否则每次对账都白跑一次 diff）")
	}
}

// 规范化后的全量 JSON 必须稳定（key 有序），否则链里的版本没法比。
func TestCanonicalJSONStable(t *testing.T) {
	a := map[string]any{"b": float64(1), "a": "x"}
	b := map[string]any{"a": "x", "b": float64(1)}
	if CanonicalJSON(a) != CanonicalJSON(b) {
		t.Fatalf("key 顺序不同应产生同一 JSON：%s vs %s", CanonicalJSON(a), CanonicalJSON(b))
	}
	if got := CanonicalJSON(map[string]any{"a": "x"}); got != `{"a":"x"}` {
		t.Fatalf("JSON 形态变了：%s", got)
	}
}

// 新建行/首次写入：还没有基线时**不能**用"本次写的几列"建残缺快照 ——
// 否则下一次对账读到整行，会把没写的列全报成"人工改动"（实测踩过）。
func TestNoteServiceWriteKeepsBaselineFull(t *testing.T) {
	obs := &ReviewRowObserver{Quiet: true} // DB=nil → 只验证分支不会 panic 的那部分
	if err := obs.NoteServiceWrite(context.Background(), "recX", "INST", nil); err != nil {
		t.Fatalf("没有字段时应直接返回: %v", err)
	}
	_ = obs
}

// 人员对象只认 id：飞书会把 [{"id"}] 补成带 avatar_url/name/en_name 的对象，
// 不归一就一直误报"人工改动"（2026-10-27 实测 3 行）。
func TestNormalizePersonIDOnly(t *testing.T) {
	written := NormalizeReviewFields(map[string]json.RawMessage{
		"发起人": json.RawMessage(`[{"id":"ou_d3038ffe8fc214c1a211217e72e55cfd"}]`),
	})
	readBack := NormalizeReviewFields(map[string]json.RawMessage{
		"发起人": json.RawMessage(`[{"avatar_url":"https://s3-imfile.feishucdn.com/x","id":"ou_d3038ffe8fc214c1a211217e72e55cfd","name":"王博纬","en_name":"王博纬"}]`),
	})
	if CanonicalJSON(written) != CanonicalJSON(readBack) {
		t.Errorf("同一个人员写进去/读回来应等价：\n  %s\n  %s",
			CanonicalJSON(written), CanonicalJSON(readBack))
	}
	// 换成另一个人（不同 id）必须还能分辨出来
	other := NormalizeReviewFields(map[string]json.RawMessage{
		"发起人": json.RawMessage(`[{"id":"ou_0000000000000000000000000000000000"}]`),
	})
	if CanonicalJSON(written) == CanonicalJSON(other) {
		t.Error("换了人（id 变了）必须能分辨")
	}
}
