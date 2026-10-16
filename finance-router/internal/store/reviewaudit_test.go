package store

import (
	"context"
	"strings"
	"testing"
)

// 快照存取 + 链记录（含 chain_id 回指）。
func TestReviewSnapshotRoundTrip(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	id, err := db.AppendReviewChain(ctx, "system", "rec1", "review_bootstrap",
		`{"changed":[],"version":{"a":1},"note":"首次观测"}`)
	if err != nil {
		t.Fatalf("AppendReviewChain: %v", err)
	}
	if id == 0 {
		t.Fatal("应返回 chain id")
	}
	if err := db.UpsertReviewSnapshot(ctx, ReviewSnapshot{
		RecordID: "rec1", InstanceCode: "INST_X", VersionHash: "h1",
		FieldsJSON: `{"a":1}`, ChainID: id,
	}); err != nil {
		t.Fatalf("UpsertReviewSnapshot: %v", err)
	}
	s, ok, err := db.ReviewSnapshotOf(ctx, "rec1")
	if err != nil || !ok {
		t.Fatalf("ReviewSnapshotOf: ok=%v err=%v", ok, err)
	}
	if s.VersionHash != "h1" || s.ChainID != id || s.InstanceCode != "INST_X" {
		t.Fatalf("读回不对：%+v", s)
	}
	if list, _ := db.ReviewSnapshots(ctx, "INST_X", 10); len(list) != 1 {
		t.Fatalf("按实例过滤应命中 1 条，得到 %d", len(list))
	}
	if list, _ := db.ReviewSnapshots(ctx, "OTHER", 10); len(list) != 0 {
		t.Fatalf("别的实例不该命中，得到 %d", len(list))
	}
}

// 链：每条都指向上一条的 row_hash；按行查历史。
func TestReviewChainLinksAndHistory(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	for i, action := range []string{"review_bootstrap", "human_edit", "service_write"} {
		if _, err := db.AppendReviewChain(ctx, "system", "rec1", action, `{"i":`+string(rune('0'+i))+`}`); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	ents, err := db.ReviewChainHistory(ctx, "rec1", "", 10)
	if err != nil || len(ents) != 3 {
		t.Fatalf("历史应有 3 条，得到 %d err=%v", len(ents), err)
	}
	// 库里第一条审计是 migrations/0011 塞的配置改名标记（"链起点"，不是哈希），
	// 所以这里第一条的 prev_hash 指向它。
	if ents[0].PrevHash == "" {
		t.Log("提示：首条 prev_hash 为空（本库没有迁移标记）")
	}
	for i := 1; i < len(ents); i++ {
		if ents[i].PrevHash != ents[i-1].RowHash {
			t.Errorf("第 %d 条的 prev_hash 应等于上一条的 row_hash", i+1)
		}
	}
	only, _ := db.ReviewChainHistory(ctx, "rec1", "human_edit", 10)
	if len(only) != 1 || only[0].Action != "human_edit" {
		t.Fatalf("按 action 过滤失败：%+v", only)
	}
	if n, brk, err := db.VerifyChain(ctx); err != nil || brk != nil || n != 4 {
		// 4 = migrations/0011 的链起点 + 本测试写的 3 条
		t.Fatalf("链应完整：n=%d brk=%v err=%v", n, brk, err)
	}
}

// 库被外部改过（把 detail 改了）→ VerifyChain 必须抓到。
func TestVerifyChainDetectsTamper(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	if _, err := db.AppendReviewChain(ctx, "system", "rec1", "human_edit", `{"a":1}`); err != nil {
		t.Fatalf("append: %v", err)
	}
	if _, err := db.AppendReviewChain(ctx, "system", "rec1", "service_write", `{"a":2}`); err != nil {
		t.Fatalf("append: %v", err)
	}
	// 触发器禁止 UPDATE —— 这正是第一道闸
	_, err := db.sql.ExecContext(ctx, `UPDATE audit_log SET detail='{"a":999}' WHERE id=2`)
	if err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("触发器应拦住 UPDATE，得到 err=%v", err)
	}
	// 绕过触发器（相当于把 db 文件拷出来改）→ 验链要发现
	if _, err := db.sql.ExecContext(ctx, `DROP TRIGGER trg_audit_no_update`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	if _, err := db.sql.ExecContext(ctx, `UPDATE audit_log SET detail='{"a":999}' WHERE id=2`); err != nil {
		t.Fatalf("update: %v", err)
	}
	n, brk, err := db.VerifyChain(ctx)
	if err != nil {
		t.Fatalf("VerifyChain: %v", err)
	}
	// id=1 是迁移链起点，id=2 是被改的那条（校验到第一处断裂就返回，n 是已校验条数）
	if brk == nil || brk.ID != 2 || n != 2 {
		t.Fatalf("应报 id=2 断链，得到 brk=%+v n=%d", brk, n)
	}
}

// 行被剔掉时链头缓存要一起删（否则重建那一行会被误报人工改动）。
func TestDeleteReviewSnapshots(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	for _, id := range []string{"rec1", "rec2"} {
		_ = db.UpsertReviewSnapshot(ctx, ReviewSnapshot{RecordID: id, VersionHash: "h"})
	}
	n, err := db.DeleteReviewSnapshots(ctx, []string{"rec1", "不存在"})
	if err != nil || n != 1 {
		t.Fatalf("应删 1 条，得到 %d err=%v", n, err)
	}
	if list, _ := db.ReviewSnapshots(ctx, "", 10); len(list) != 1 || list[0].RecordID != "rec2" {
		t.Fatalf("剩下的应是 rec2：%+v", list)
	}
}

// 最近的人工改动（跨行，倒序）。
func TestRecentReviewChain(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	_, _ = db.AppendReviewChain(ctx, "system", "rec1", "service_write", `{}`)
	_, _ = db.AppendReviewChain(ctx, "human", "rec1", "human_edit", `{"changed":[{"field":"核对结果"}]}`)
	_, _ = db.AppendReviewChain(ctx, "human", "rec2", "human_edit", `{"changed":[{"field":"已归档"}]}`)
	ents, err := db.RecentReviewChain(ctx, "human_edit", 10)
	if err != nil || len(ents) != 2 {
		t.Fatalf("应有 2 条人工改动，得到 %d err=%v", len(ents), err)
	}
	if ents[0].EntityID != "rec2" {
		t.Fatalf("应倒序（最新在前），得到 %+v", ents[0])
	}
	d := ParseReviewChainDetail(ents[0].Detail)
	if len(d.Changed) != 1 || d.Changed[0].Field != "已归档" {
		t.Fatalf("detail 解析失败：%+v", d)
	}
}
