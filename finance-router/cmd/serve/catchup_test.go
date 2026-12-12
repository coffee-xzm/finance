package main

import (
	"testing"
	"time"
)

// TestCatchUpDue 锁住 2026-12-12 口径：补漏默认每 2 天一次（节拍存本地库）。
func TestCatchUpDue(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.Local)
	interval := catchUpInterval
	if interval != 48*time.Hour {
		t.Fatalf("catchUpInterval = %v，want 48h", interval)
	}
	if !catchUpDue(time.Time{}, now, interval) {
		t.Error("从没跑过 → 应该立即扫")
	}
	if catchUpDue(now.Add(-47*time.Hour), now, interval) {
		t.Error("47 小时前跑过 → 还没到点")
	}
	if !catchUpDue(now.Add(-48*time.Hour), now, interval) {
		t.Error("恰好 48 小时 → 到点")
	}
	if !catchUpDue(now.Add(-49*time.Hour), now, interval) {
		t.Error("49 小时前跑过（例如重启后）→ 到点")
	}
}
