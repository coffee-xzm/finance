package pipeline

import (
	"fmt"
	"strings"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/store"
)

// buyerProblem 校验一张发票的「购买方信息」是不是我们学校的开票主体。
//
// 口径（2026-11-06 用户定）：票面购买方名称必须完全等于配置的名称（去空白后逐字相等），
// 纳税人识别号必须完全等于配置的税号（去空白、转大写后比较）。对不上 = 这张票不是开给
// 我们学校的 → 退回发起人重开。
//
// 判定顺序上**税号是权威**：税号一致就认这张票是我们学校的（名称读不到不算毛病）；
// 税号不一致、或名称明确写了别的单位，才算"开错主体"。
//
// 返回值：
//
//	problem 非空 = 有问题，直接拼进「差异说明」；
//	hard        = true 表示**读到了值但对不上**（明确开错主体，应退回发起人）。
//
// 为什么读不到不算 hard：OCR/文字层读不出来是识别问题，不等于票开错了。
// 这种情况标「存疑」交人工，避免因为识别失败把一批正常单退回去。
func buyerProblem(cfg *config.Config, evs []store.Evidence) (string, bool) {
	if cfg == nil {
		return "", false
	}
	wantName := strings.TrimSpace(cfg.Dict.Rules.InvoiceBuyerName)
	wantTax := strings.TrimSpace(cfg.Dict.Rules.InvoiceBuyerTaxID)
	if wantName == "" && wantTax == "" {
		return "", false // 校验未启用
	}

	var name, tax string
	for _, e := range evs {
		if name == "" && strings.TrimSpace(e.BuyerName) != "" {
			name = e.BuyerName
		}
		if tax == "" && strings.TrimSpace(e.BuyerTaxID) != "" {
			tax = e.BuyerTaxID
		}
	}
	if name == "" && tax == "" {
		return "读不到购买方名称与纳税人识别号（无法确认开票主体）", false
	}

	// ① 税号能读到：它是开票主体的唯一标识，以它为准。
	if tax != "" && wantTax != "" {
		if normalizeTaxID(tax) != normalizeTaxID(wantTax) {
			msg := fmt.Sprintf("购买方纳税人识别号是「%s」，应为「%s」",
				normalizeTaxID(tax), wantTax)
			// 名称也不对时一并说出来，便于提交人一次改全。
			if wantName != "" && name != "" && normalizePartyName(name) != normalizePartyName(wantName) {
				msg += fmt.Sprintf("；名称是「%s」，应为「%s」", normalizePartyName(name), wantName)
			}
			return "购买方不符：" + msg, true
		}
		// 税号一致：名称若也读到了但写的是别的单位，仍然算不符（票面自相矛盾）。
		if wantName != "" && name != "" && normalizePartyName(name) != normalizePartyName(wantName) {
			return fmt.Sprintf("购买方不符：名称是「%s」，应为「%s」（税号一致）",
				normalizePartyName(name), wantName), true
		}
		return "", false
	}

	// ② 税号读不到：只能靠名称，判不出"确认一致"，最多是"没发现问题"。
	var problems []string
	if wantName != "" && name != "" && normalizePartyName(name) != normalizePartyName(wantName) {
		problems = append(problems, fmt.Sprintf("购买方名称是「%s」，应为「%s」",
			normalizePartyName(name), wantName))
	}
	if wantTax != "" && tax == "" {
		problems = append(problems, "读不到购买方纳税人识别号")
	}
	if len(problems) == 0 {
		return "", false
	}
	hard := name != "" && wantName != "" && normalizePartyName(name) != normalizePartyName(wantName)
	return "购买方不符：" + strings.Join(problems, "；"), hard
}

// normalizePartyName 去掉所有空白（含全角空格）再比较 —— 票面上「合肥 工业大学」
// 这种排版空格不该算不同主体，但**不做**模糊匹配（不会把"合肥工业大学(宣城校区)"当成同一家）。
func normalizePartyName(s string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(s, "\u3000", " ")), "")
}

// normalizeTaxID 去空白并转大写：税号里的字母大小写、排版空格都不该影响判定。
func normalizeTaxID(s string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.ReplaceAll(s, "\u3000", " ")) {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
