// applyident.go —— "申请编号"这种事情，只能从**稳定身份**取，绝不能取展示文本。
//
// 起因（2026-10-07 实测事故）：代建流水行时把「🔗 关联申请单ID」的链接文本统一写成
// "查看采购审批"（一个纯按钮文案），「27采购申请表」的「申请编号」列同样写的是这个
// 文案。而下游两处都拿 `text` 当编号用：
//
//	① purchase_no  用它当「关联采购审批号」→ 核对表里存了"查看采购审批"；
//	② invoiceprogress 拿它跟流水行的「🔗 关联申请单ID」文本对齐 →
//	   所有文案相同的行互相命中 —— 一张发票单通过，把 6 行**别人的**流水行
//	   全标成了「已通过」（10/07 EA990239 通过：1+5+1=7 行）。
//
// 修法：展示文本只当"提示"，身份一律走 ①文本若是纯数字编号就直接用；
// ②否则从链接里取 `instanceId`（审批实例 code）→ 查实例详情的 `serial_number`。
package pipeline

import (
	"context"
	"encoding/json"
	"net/url"
	"regexp"
	"strings"

	"github.com/coffee/finance-router/internal/feishu"
)

// instanceIDInLink 匹配链接里的 instanceId（两种写法都实测过）：
//
//	新：...path=pc%2Fpages%2Fin-process%2Findex%3FinstanceId%3DF1AC777F-1636-...
//	旧：...path=pages/detail/index?instanceId=7686882504268319676&source=bitable
var instanceIDInLink = regexp.MustCompile(`instanceId=(?:%3D|=)?([A-Za-z0-9-]{8,})`)

// looksLikeApplySerial 判断一个字符串是不是"申请编号"。
//
// 本租户实测形态：12 位数字（202609300002，四位年+四位月日+四位序号）。
// 这里要求 **12–20 位纯数字**：
//   - 下界 12：把"查看采购审批"这类文案（非数字）和短数字串挡在外面；
//   - 上界 20：长数字串（19 位）是审批实例的**内部数字 ID**，不是给人看的编号。
func looksLikeApplySerial(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) < 12 || len(s) > 20 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// linkInstanceCode 从多维表格的链接字段里取审批实例 code；取不到返回空串。
//
// 旧写法的 instanceId 是**数字内部 ID**（不是实例 code），所以只认带 "-" 的形态。
func linkInstanceCode(raw json.RawMessage) string {
	link := linkOfField(raw)
	if link == "" {
		return ""
	}
	if dec, err := url.QueryUnescape(link); err == nil {
		link = dec
	}
	m := instanceIDInLink.FindStringSubmatch(link)
	if len(m) < 2 || !strings.Contains(m[1], "-") {
		return ""
	}
	return m[1]
}

// linkOfField 从链接字段（单值或数组）里取 link 字符串。
func linkOfField(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var one struct {
		Link string `json:"link"`
	}
	if json.Unmarshal(raw, &one) == nil && strings.TrimSpace(one.Link) != "" {
		return strings.TrimSpace(one.Link)
	}
	var arr []struct {
		Link string `json:"link"`
	}
	if json.Unmarshal(raw, &arr) == nil && len(arr) > 0 {
		return strings.TrimSpace(arr[0].Link)
	}
	return ""
}

// applyLinkValue 组装链接字段的值：链接可点，文本是**申请编号**（身份），不是按钮文案。
// 拿不到申请编号时留空文本（宁可只显示链接，也不要写一个会被当成编号的标签）。
func applyLinkValue(link, serial string) map[string]string {
	return map[string]string{"link": link, "text": strings.TrimSpace(serial)}
}

// applySerialResolver 把"编号字段"解析成真正的申请编号，并缓存实例详情查询。
//
// 同一个 run 里同一实例只查一次；查不到的记成空串（避免反复打接口）。
type applySerialResolver struct {
	c     *feishu.Client
	cache map[string]string
	calls int
}

func newApplySerialResolver(c *feishu.Client) *applySerialResolver {
	return &applySerialResolver{c: c, cache: map[string]string{}}
}

// serialOfRaw 解析一个字段值：文本本身是编号就用它，否则顺着链接里的实例 code 查。
func (r *applySerialResolver) serialOfRaw(ctx context.Context, raw json.RawMessage) string {
	if s := plainTextField(raw); looksLikeApplySerial(s) {
		return s // 文本字段（核对表的「关联采购审批号」就是这种）
	}
	if s := urlText(raw); looksLikeApplySerial(s) {
		return s // 链接字段，文本写的正好是编号
	}
	code := linkInstanceCode(raw)
	if code == "" {
		return ""
	}
	return r.serialOfInstance(ctx, code)
}

// plainTextField 取"值就是裸字符串"的字段（文本/电话/公式等）原文。
func plainTextField(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	return ""
}

// serialOfInstance 查审批实例的「审批编号」（serial_number）。查不到返回空串。
func (r *applySerialResolver) serialOfInstance(ctx context.Context, code string) string {
	if v, ok := r.cache[code]; ok {
		return v
	}
	r.cache[code] = "" // 先落空值，保证失败也只查一次
	if r.c == nil || code == "" {
		return ""
	}
	r.calls++
	det, _, err := r.c.GetInstanceDetail(ctx, code)
	if err != nil || det == nil {
		return ""
	}
	serial := strings.TrimSpace(det.SerialNumber)
	if !looksLikeApplySerial(serial) {
		return ""
	}
	r.cache[code] = serial
	return serial
}
