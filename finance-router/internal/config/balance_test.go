package config

import "testing"

// TestPurchaseBalanceOn 锁住"什么时候这个功能是开的"：
// 没配表 = 静默关闭（否则每次采购都会去打一张不存在的表）；
// 显式 enabled:false = 关；配了 app_token+table = 开。
func TestPurchaseBalanceOn(t *testing.T) {
	var c Config
	if c.PurchaseBalanceOn() {
		t.Error("什么都没配时不该开")
	}
	c.PurchaseBalance.AppToken = "app-x"
	if c.PurchaseBalanceOn() {
		t.Error("只配了一半（缺 table）不该开")
	}
	c.PurchaseBalance.Table = "tbl-x"
	if !c.PurchaseBalanceOn() {
		t.Error("配齐 app_token+table 应该开")
	}
	off := false
	c.PurchaseBalance.Enabled = &off
	if c.PurchaseBalanceOn() {
		t.Error("显式 enabled:false 应当关掉（即使表配齐了）")
	}
	on := true
	c.PurchaseBalance.Enabled = &on
	if !c.PurchaseBalanceOn() {
		t.Error("显式 enabled:true 应当开")
	}
}

// TestPurchaseBalanceFields 列名默认值与覆盖。
func TestPurchaseBalanceFields(t *testing.T) {
	var c Config
	if got := c.PurchaseBalanceGroupField(); got != "🔗 项目组" {
		t.Errorf("默认项目组列名 = %q", got)
	}
	if got := c.PurchaseBalanceField(); got != "可用余额" {
		t.Errorf("默认余额列名 = %q", got)
	}
	c.PurchaseBalance.GroupField = " 组 "
	c.PurchaseBalance.BalanceField = "余额"
	if got := c.PurchaseBalanceGroupField(); got != "组" {
		t.Errorf("覆盖后应去空格，得到 %q", got)
	}
	if got := c.PurchaseBalanceField(); got != "余额" {
		t.Errorf("覆盖后 = %q", got)
	}
}
