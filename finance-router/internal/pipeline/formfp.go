// formfp.go —— 给"表单里这一批附件"算一个**稳定指纹**。
//
// 用途（见 migrations/0013）：判断"本人有没有在服务代建之后补/换过附件"。
// 只有指纹变了才值得重抽 —— 用"本地有没有证据"当判据会漏掉
// "代建时预填了付款截图、本人后来才补发票"这一类（实测留下僵尸「缺件」行）。
//
// 难点：飞书表单里的附件是**签名 URL**，每次读实例详情都会变（query 里的
// x-expires / x-signature / authcode 有效期），直接拿 URL 做指纹会"每次都变"，
// 于是每 10 分钟的补漏扫描都会重下一遍图。所以这里只取 URL 里**稳定的身份**：
//
//	drive 直链：authcode（base64）里解出的 `ID:<file_id>`（起止时间会变，file_id 不变）
//	审批附件：scheme+host+path（路径里已含 日期/文件号/uuid）
//
// 控件名也进指纹：同一个文件从"发票"挪到"订单截图"应当算改过。
package pipeline

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"github.com/coffee/finance-router/internal/feishu"
)

// reAuthcodeID 抓 authcode 明文里的文件 id。
// 明文形如 `<hash>_<hash>_ID:<file_id>_<起>_<止>_V3`。
var reAuthcodeID = regexp.MustCompile(`ID:([0-9]{5,})`)

// FormFingerprint 返回表单里全部附件控件的稳定指纹；没有任何附件时返回空串。
//
// 空串的语义是"没什么可抽的"，调用方必须把它当成"不需要重抽"。
func FormFingerprint(ws []feishu.FormWidget) string {
	var parts []string
	for _, w := range ws {
		if !feishu.IsAttachmentType(w.Type) {
			continue
		}
		urls := w.AttachmentURLs()
		if len(urls) == 0 {
			continue
		}
		ids := make([]string, 0, len(urls))
		for _, u := range urls {
			ids = append(ids, AttachmentIdentity(u))
		}
		sort.Strings(ids)
		parts = append(parts, w.Name+":"+strings.Join(ids, ","))
	}
	if len(parts) == 0 {
		return ""
	}
	sort.Strings(parts)
	sum := sha256.Sum256([]byte(strings.Join(parts, "|")))
	return hex.EncodeToString(sum[:8])
}

// NeedReextract 判断"当前表单附件指纹"相比"上次抽取时记下的指纹"是否值得重抽。
//
// 规则（保持保守）：表单里一条附件都没有 → 不抽；指纹与上次一样 → 不抽。
func NeedReextract(stored, current string) bool {
	if current == "" {
		return false
	}
	return stored != current
}

// hasErrorFile 报告这批文件里有没有下载/识别失败的。
//
// 失败的这一次**不记指纹**（见 extract.go 的调用处）：否则一次接口超时就会被
// 当成"这批附件已经看过"，那张单永远停在缺件/存疑，再也不会自愈。
func hasErrorFile(fs []FileMeta) bool {
	for _, f := range fs {
		if f.Status == "ERROR" {
			return true
		}
	}
	return false
}

// AttachmentIdentity 把一条附件 URL 归一成**稳定标识**（去掉每次读取都会变的签名参数）。
//
// 导出是为了可诊断：日志/运维探针能直接看到"这条 URL 被认成了哪张图"，
// 不必猜指纹为什么变/没变。
func AttachmentIdentity(u string) string {
	parsed, err := url.Parse(u)
	if err != nil {
		return u // 不是 URL（如 file_token 形态）：原样用
	}
	if c := parsed.Query().Get("code"); c != "" {
		if id := authcodeFileID(c); id != "" {
			return "drive:" + id
		}
	}
	return parsed.Scheme + "://" + parsed.Host + parsed.Path
}

// authcodeFileID 从 authcode 里解出文件 id：先试原样，再试四种 base64 变体。
// 解不出来返回空串（调用方退回"路径当身份"，绝不退回整条 URL —— 那会导致每次
// 读取指纹都变，补漏扫描就会无限重抽）。
func authcodeFileID(code string) string {
	if m := reAuthcodeID.FindStringSubmatch(code); m != nil {
		return m[1]
	}
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding, base64.RawStdEncoding,
		base64.URLEncoding, base64.RawURLEncoding,
	} {
		b, err := enc.DecodeString(code)
		if err != nil {
			continue
		}
		if m := reAuthcodeID.FindSubmatch(b); m != nil {
			return string(m[1])
		}
	}
	return ""
}
