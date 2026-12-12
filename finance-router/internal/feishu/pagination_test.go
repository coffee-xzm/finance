package feishu

import (
	"fmt"
	"testing"
)

// mkInstance 造一条"实例搜索结果"。
func mkInstance(code string) InstanceSearchItem {
	var it InstanceSearchItem
	it.Instance.Code = code
	it.Instance.Status = "APPROVED"
	return it
}

// TestQueryInstancesPaginated 锁住 2026-12-12 的修复：
//   - 正常翻页要取全（179 条 = 2 页）；
//   - 飞书"第 2 页重复第 1 页"的 bug 不能打满 100 页（否则 100 次 API 调用）；
//   - 重复 code 要去重。
func TestQueryInstancesPaginated(t *testing.T) {
	// ① 正常：100 + 79
	calls := 0
	got, err := queryInstancesPaginated(func(token string) (instancePage, error) {
		calls++
		if token == "" {
			items := make([]InstanceSearchItem, 100)
			for i := range items {
				items[i] = mkInstance(fmt.Sprintf("CODE-%03d", i))
			}
			return instancePage{Items: items, Total: 179, HasMore: true, PageToken: "t1"}, nil
		}
		items := make([]InstanceSearchItem, 79)
		for i := range items {
			items[i] = mkInstance(fmt.Sprintf("CODE-%03d", 100+i))
		}
		return instancePage{Items: items, Total: 179, HasMore: false}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 179 || calls != 2 {
		t.Errorf("正常翻页：拿到 %d 条、调 %d 次，want 179 条 / 2 次", len(got), calls)
	}

	// ② 飞书分页 bug：第 2 页起一直重复第 1 页（同 token、has_more=true）
	calls = 0
	got, err = queryInstancesPaginated(func(token string) (instancePage, error) {
		calls++
		items := make([]InstanceSearchItem, 100)
		for i := range items {
			items[i] = mkInstance(fmt.Sprintf("CODE-%03d", i))
		}
		return instancePage{Items: items, Total: 10000, HasMore: true, PageToken: "same-token"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 100 || calls != 2 {
		t.Errorf("重复页 bug：拿到 %d 条、调 %d 次，want 100 条 / 2 次（第 2 页无新增就该停）",
			len(got), calls)
	}

	// ③ 跨页重复 code 去重
	page := 0
	got, err = queryInstancesPaginated(func(token string) (instancePage, error) {
		page++
		if page == 1 {
			items := make([]InstanceSearchItem, 100)
			for i := range items {
				items[i] = mkInstance(fmt.Sprintf("CODE-%03d", i))
			}
			return instancePage{Items: items, Total: 150, HasMore: true, PageToken: "t1"}, nil
		}
		items := make([]InstanceSearchItem, 100)
		for i := range items {
			items[i] = mkInstance(fmt.Sprintf("CODE-%03d", 50+i))
		}
		return instancePage{Items: items, Total: 150, HasMore: false}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 150 {
		t.Errorf("跨页去重后 %d 条，want 150", len(got))
	}
}
