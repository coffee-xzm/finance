// media.go —— 上传附件前**按字节头纠正文件名与 MIME**。
//
// 为什么需要（2026-10-27 用户报「部分图损坏」）：
//
//	飞书是**按文件名后缀**判定附件类型的（实测：叫 .jpg 的存成 image/jpeg，
//	叫 .bin 的存成 application/octet-stream，叫 .pdf 的存成 application/pdf），
//	而我们上传的字节常常跟名字对不上：
//	  · 发票：OCR 要求图片，所以把 PDF 转成 300dpi PNG，但文件名沿用了「xxx.pdf」
//	    → 飞书当成 PDF 打开一个 PNG → 表里点开就是「文件已损坏」；
//	  · 付款截图：从登记单转存时名字叫「付款截图-<code>-1」（无后缀）→ 飞书存成
//	    .bin / application/octet-stream → 预览里什么都看不到。
//
// 所以在**唯一的两个上传出口**里做两件事：① 由字节头判断真实类型；
// ② 后缀不对就改掉（保留原词干），并给 multipart part 设上正确的 Content-Type。
package feishu

import (
	"bytes"
	"fmt"
	"mime/multipart"
	"net/textproto"
	"path"
	"strings"
)

// MediaKind 是"按字节头认出来"的媒体类型。
type MediaKind struct {
	Ext      string // 规范后缀，含点：.png/.jpg/.webp/.gif/.pdf
	MIMEType string // 写进 multipart part 头
}

// SniffMedia 只看字节头（文件可能很大，不整份解码）。
// 认不出来返回零值 false —— 这时调用方应当**原样上传**，不要瞎改名字。
func SniffMedia(data []byte) (MediaKind, bool) {
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return MediaKind{".png", "image/png"}, true
	case bytes.HasPrefix(data, []byte("\xff\xd8\xff")):
		return MediaKind{".jpg", "image/jpeg"}, true
	case len(data) > 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return MediaKind{".webp", "image/webp"}, true
	case bytes.HasPrefix(data, []byte("GIF8")):
		return MediaKind{".gif", "image/gif"}, true
	case bytes.HasPrefix(data, []byte("%PDF")):
		return MediaKind{".pdf", "application/pdf"}, true
	}
	return MediaKind{}, false
}

// NormalizeMediaName 让"文件名后缀"与真实内容一致，并返回应设的 MIME。
//
// 例子（都是线上真实数据）：
//
//	"18.06元-飞镖组.pdf" + PNG 字节      → "18.06元-飞镖组.png" / image/png
//	"付款截图-074DF829-1"  + JPEG 字节   → "付款截图-074DF829-1.jpg" / image/jpeg
//	"机械组2mm玻纤570.png" + JPEG 字节   → "机械组2mm玻纤570.jpg" / image/jpeg
//	认不出类型                            → 原样返回，MIME 留空（让飞书自己按名字判）
func NormalizeMediaName(name string, data []byte) (string, string) {
	kind, ok := SniffMedia(data)
	if !ok {
		return name, ""
	}
	base := strings.TrimSpace(name)
	if base == "" {
		base = "file"
	}
	// 去掉原后缀（只处理常见的一层后缀；点开头的隐藏名不动）
	stem := base
	if ext := path.Ext(base); ext != "" && len(ext) <= 6 && !strings.HasPrefix(base, ext) {
		stem = strings.TrimSuffix(base, ext)
	}
	if stem == "" {
		stem = "file"
	}
	if strings.EqualFold(path.Ext(base), kind.Ext) || (kind.Ext == ".jpg" && strings.EqualFold(path.Ext(base), ".jpeg")) {
		return base, kind.MIMEType // 名字本来就对，保留原样
	}
	return stem + kind.Ext, kind.MIMEType
}

// createFormFile 是 multipart.CreateFormFile 的加强版：可以带上真实的 Content-Type。
//
// Go 标准库的 CreateFormFile 固定写 application/octet-stream —— 对飞书来说
// 光靠它不够（它看后缀），但两个都给对最稳。
func createFormFile(mw *multipart.Writer, field, fileName, contentType string) (interface {
	Write([]byte) (int, error)
}, error) {
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%q`, field, fileName))
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	h.Set("Content-Type", contentType)
	return mw.CreatePart(h)
}
