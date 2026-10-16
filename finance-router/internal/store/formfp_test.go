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
