package pipeline

import (
	"testing"

	"github.com/coffee/finance-router/internal/feishu"
)

// 判断"要不要修"：内容认得出来、且名字后缀或飞书存类型与内容不符 → 修。
func TestNeedsRename(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n....")
	jpg := []byte("\xff\xd8\xff\xe0....")

	// ① 发票：PNG 内容 + .pdf 名字 + 飞书存成 pdf → 要修
	if fixed, real, need := needsRename("48.9-视觉组.pdf", "application/pdf", png); !need || fixed != "48.9-视觉组.png" || real != ".png" {
		t.Errorf("PNG 叫 .pdf 应修：fixed=%q real=%q need=%v", fixed, real, need)
	}
	// ② 付款截图：JPEG 内容 + 无后缀 + octet-stream → 要修
	if fixed, _, need := needsRename("付款截图-074DF829-1", "application/octet-stream", jpg); !need || fixed != "付款截图-074DF829-1.jpg" {
		t.Errorf("无后缀 JPEG 应修：%q %v", fixed, need)
	}
	// ③ 名字对、类型也对 → 不修
	if _, _, need := needsRename("a.jpg", "image/jpeg", jpg); need {
		t.Error("正常的 JPEG 不该动")
	}
	// ④ 名字对但飞书存成 octet-stream（预览照样坏）→ 要修
	if _, _, need := needsRename("a.jpg", "application/octet-stream", jpg); !need {
		t.Error("存成 octet-stream 的 JPEG 应该修（预览打不开）")
	}
	// ⑤ 真实的 PDF 不动
	if _, _, need := needsRename("发票.pdf", "application/pdf", []byte("%PDF-1.7 x")); need {
		t.Error("真 PDF 不该被改名")
	}
	// ⑥ 认不出内容 → 不动
	if _, _, need := needsRename("x.bin", "application/octet-stream", []byte("hello")); need {
		t.Error("认不出内容时不该乱改")
	}
	_ = feishu.SniffMedia
}
