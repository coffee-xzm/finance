package store

import (
	"context"
	"testing"
)

// 指纹要能存能取 —— 补漏扫描靠它判断"本人补没补附件"。
func TestFormFingerprintRoundTrip(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	sub := mkSub("INST_FP", "缺件")
	sub.FormFingerprint = "fp-1"
	if err := db.SaveInstance(ctx, sub, nil); err != nil {
		t.Fatalf("SaveInstance: %v", err)
	}
	got, ok, err := db.FormFingerprintOf(ctx, "INST_FP")
	if err != nil || !ok {
		t.Fatalf("FormFingerprintOf: ok=%v err=%v", ok, err)
	}
	if got != "fp-1" {
		t.Fatalf("指纹 = %q，期望 fp-1", got)
	}

	// 抽第二次、附件变了 → 覆盖。
	sub.FormFingerprint = "fp-2"
	if err := db.SaveInstance(ctx, sub, nil); err != nil {
		t.Fatalf("SaveInstance(2): %v", err)
	}
	if got, _, _ = db.FormFingerprintOf(ctx, "INST_FP"); got != "fp-2" {
		t.Fatalf("指纹 = %q，期望 fp-2", got)
	}
}

// 写 submission 的路径不止抽取一条（重复拦截走 UpsertSubmission、
// 元信息刷新走 UpdateSubmissionMeta），空指纹不能把已有指纹抹掉。
func TestFormFingerprintNotWipedByEmpty(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	sub := mkSub("INST_FP2", "一致")
	sub.FormFingerprint = "keep-me"
	if err := db.SaveInstance(ctx, sub, nil); err != nil {
		t.Fatalf("SaveInstance: %v", err)
	}
	blank := mkSub("INST_FP2", "重复")
	if err := db.UpsertSubmission(ctx, blank); err != nil {
		t.Fatalf("UpsertSubmission: %v", err)
	}
	if got, _, _ := db.FormFingerprintOf(ctx, "INST_FP2"); got != "keep-me" {
		t.Fatalf("空指纹把已有值抹掉了：%q", got)
	}
	if err := db.UpdateSubmissionMeta(ctx, blank); err != nil {
		t.Fatalf("UpdateSubmissionMeta: %v", err)
	}
	if got, _, _ := db.FormFingerprintOf(ctx, "INST_FP2"); got != "keep-me" {
		t.Fatalf("刷新元信息把指纹抹掉了：%q", got)
	}
}

// 没入库的实例：指纹为空、ok=false，不报错。
func TestFormFingerprintOfUnknown(t *testing.T) {
	db := newTestDB(t)
	got, ok, err := db.FormFingerprintOf(context.Background(), "INST_NOPE")
	if err != nil || ok || got != "" {
		t.Fatalf("未知实例应返回 (\"\", false, nil)，得到 (%q,%v,%v)", got, ok, err)
	}
}

// 记下"这单在核对表里写过哪些行"（migrations/0014）：空了要能清、
// 空值不能反向把已有记录抹掉（抽取路径不知道这些 id）。
func TestReviewRecordIDsRoundTrip(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	sub := mkSub("INST_RID", "缺件")
	if err := db.SaveInstance(ctx, sub, nil); err != nil {
		t.Fatalf("SaveInstance: %v", err)
	}
	if err := db.SetReviewRecordIDs(ctx, "INST_RID", []string{"rec1", "rec2"}); err != nil {
		t.Fatalf("SetReviewRecordIDs: %v", err)
	}
	insts, err := db.SyncInstanceOne(ctx, "INST_RID")
	if err != nil || len(insts) != 1 {
		t.Fatalf("SyncInstanceOne: %v len=%d", err, len(insts))
	}
	if got := insts[0].Sub.ReviewRecordIDs; len(got) != 2 || got[0] != "rec1" || got[1] != "rec2" {
		t.Fatalf("读回 = %v，期望 [rec1 rec2]", got)
	}
	// 再抽一次（UpdateSubmissionMeta/upsert 都不带这些 id）→ 不能被抹掉
	if err := db.UpdateSubmissionMeta(ctx, sub); err != nil {
		t.Fatalf("UpdateSubmissionMeta: %v", err)
	}
	if err := db.SaveInstance(ctx, sub, nil); err != nil {
		t.Fatalf("SaveInstance(2): %v", err)
	}
	if insts, _ = db.SyncInstanceOne(ctx, "INST_RID"); len(insts[0].Sub.ReviewRecordIDs) != 2 {
		t.Fatalf("空值把已有 record id 抹掉了：%v", insts[0].Sub.ReviewRecordIDs)
	}
	// 清空 = 恢复重建的开关
	if err := db.SetReviewRecordIDs(ctx, "INST_RID", nil); err != nil {
		t.Fatalf("清空: %v", err)
	}
	if insts, _ = db.SyncInstanceOne(ctx, "INST_RID"); len(insts[0].Sub.ReviewRecordIDs) != 0 {
		t.Fatalf("清空后应为空：%v", insts[0].Sub.ReviewRecordIDs)
	}
}
