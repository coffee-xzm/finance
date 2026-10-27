package feishu

import "testing"

// 线上真实数据里的三种"名字骗人"：发票 PNG 叫 .pdf、付款截图没后缀、名字 .png 内容是 JPEG。
// 飞书按后缀判类型 → 表里点开就是"文件已损坏"，所以上传前必须改名。
func TestNormalizeMediaName(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n" + "xxxx")
	jpg := []byte("\xff\xd8\xff\xe0" + "xxxx")
	pdf := []byte("%PDF-1.7\nxxxx")

	cases := []struct {
		name, wantName, wantMime string
		data                     []byte
	}{
		{"48.9-视觉组.pdf", "48.9-视觉组.png", "image/png", png},            // 发票：PNG 叫 .pdf
		{"付款截图-AD06F493-1", "付款截图-AD06F493-1.jpg", "image/jpeg", jpg}, // 无后缀
		{"机械组2mm玻纤570.png", "机械组2mm玻纤570.jpg", "image/jpeg", jpg},     // .png 装 JPEG
		{"Screenshot_2026-10-19.jpg", "Screenshot_2026-10-19.jpg", "image/jpeg", jpg},
		{"a.jpeg", "a.jpeg", "image/jpeg", jpg},          // .jpeg 也算对
		{"真实发票.pdf", "真实发票.pdf", "application/pdf", pdf}, // 真 PDF 不动
		{"未知文件.bin", "未知文件.bin", "", []byte("hello")},    // 认不出就不碰
	}
	for _, c := range cases {
		got, mime := NormalizeMediaName(c.name, c.data)
		if got != c.wantName || mime != c.wantMime {
			t.Errorf("NormalizeMediaName(%q) = (%q,%q)，want (%q,%q)",
				c.name, got, mime, c.wantName, c.wantMime)
		}
	}
}

func TestSniffMedia(t *testing.T) {
	if k, ok := SniffMedia([]byte("GIF89a....")); !ok || k.Ext != ".gif" {
		t.Errorf("GIF 识别失败: %#v %v", k, ok)
	}
	if _, ok := SniffMedia(nil); ok {
		t.Error("空数据不该被认成媒体")
	}
}
