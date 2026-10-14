package pipeline

import (
	"strings"
	"testing"

	"github.com/coffee/finance-router/internal/config"
)

// TestFirstNumber 锁住"多维表格里的数字字段有哪几种形态"。
//
// ★ 前三条是**线上真实抓到的**（「项目组可用余额」表的 总额/已用/可用余额）：
// 公式字段给的是 {"type":2,"value":[1500]}，而不是裸数字 ——
// 只认裸数字会让余额永远读成 0，而 0 在这张表里是**合法值**，于是没人会发现读错了。
func TestFirstNumber(t *testing.T) {
	cases := []struct {
		raw  string
		want float64
	}{
		{`1500`, 1500},                                // 数字字段（总额）
		{`{"type":2,"value":[1500]}`, 1500},           // 公式字段（可用余额）
		{`{"type":2,"value":[-5346.99]}`, -5346.99},   // 公式字段：负数（超支）
		{`{"type":2,"value":[0]}`, 0},                 // 真的是 0
		{`"1500"`, 1500},                              // 文本里写的数
		{`[340.4100000000001]`, 340.4100000000001},    // 裸数组
		{`{"value":1500}`, 1500},                      // 包一层
		{`{"type":2,"value":[{"value":12.5}]}`, 12.5}, // 再包一层
		{``, 0},                          // 空
		{`null`, 0},                      // 空值
		{`"不是数字"`, 0},                    // 读不到
		{`{"type":1,"value":["文本"]}`, 0}, // 读不到
	}
	for _, c := range cases {
		if got := firstNumber([]byte(c.raw)); got != c.want {
			t.Errorf("firstNumber(%s) = %v, want %v", c.raw, got, c.want)
		}
	}
}

// TestPurchaseBalanceText 锁住私信正文：必须报出**项目组**与**余额原值**，
// 余额为负时要有一句人话提醒；刻意不列明细（这条消息只回答"这组还剩多少钱"）。
func TestPurchaseBalanceText(t *testing.T) {
	cfg := &config.Config{}
	cfg.Dict = config.DefaultDict()
	info := &purchaseInfo{
		InstanceCode: "C-1", SerialNumber: "202610130006",
		ProjectName: "拉簧", ProjectGroup: "步兵组",
	}

	got := purchaseBalanceText(cfg, info, -5346.99)
	for _, want := range []string{"步兵组", "-5346.99", "202610130006", "拉簧"} {
		if !strings.Contains(got, want) {
			t.Errorf("正文里缺 %q：\n%s", want, got)
		}
	}
	if !strings.Contains(got, "超支") {
		t.Errorf("负数余额应提醒超支：\n%s", got)
	}
	if strings.Contains(got, "明细") {
		t.Errorf("不该列费用明细（这条消息只报余额）：\n%s", got)
	}

	// 正数余额：不加超支提醒
	if pos := purchaseBalanceText(cfg, info, 441); strings.Contains(pos, "超支") {
		t.Errorf("正数余额不该提醒超支：\n%s", pos)
	} else if !strings.Contains(pos, "441.00") {
		t.Errorf("余额应保留两位小数：\n%s", pos)
	}
}
