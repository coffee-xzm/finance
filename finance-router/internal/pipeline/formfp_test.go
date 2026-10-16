package pipeline

import (
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/coffee/finance-router/internal/feishu"
)

// authcode 造一条飞书 drive 直链的 authcode：明文形如
// `<hash>_<hash>_ID:<file_id>_<起>_<止>_V3`（起止时间每次读都会变，file_id 不变）。
func authcode(fileID, start, end string) string {
	plain := "aa11bb22_cc33dd44_ID:" + fileID + "_" + start + "_" + end + "_V3"
	return base64.StdEncoding.EncodeToString([]byte(plain))
}

func driveURL(fileID, start, end string) string {
	return "https://internal-api-drive-stream.feishu.cn/space/api/box/stream/download/authcode/?code=" +
		authcode(fileID, start, end)
}

// approvalURL 造一条审批附件直链：路径里含 日期/文件号/uuid，query 是签名。
func approvalURL(day, fileID, uuid, sig string) string {
	return "https://lf6-approval-sign.feishucdn.com/lark-approval-attachment/attachment/" +
		day + "/" + fileID + "/" + uuid + ".jpg?lk3s=d810e0ef&x-expires=1&x-signature=" + sig
}

func attWidget(name, typ string, urls ...string) feishu.FormWidget {
	b, _ := json.Marshal(urls)
	return feishu.FormWidget{Name: name, Type: typ, Value: b}
}

// ★ 核心验收：同一张图、每次读到的签名/有效期都不同 → 指纹必须一样。
//
// 反例（改版前的隐患）：直接拿 URL 当指纹，补漏扫描每 10 分钟就会判定"附件变了"，
// 于是无限重下重抽。
func TestFormFingerprintIgnoresSignature(t *testing.T) {
	first := []feishu.FormWidget{
		attWidget("发票", "attachmentV2", driveURL("12345", "1792000000", "1792100000")),
		attWidget("付款记录", "attachmentV2", approvalURL("20260930", "777", "uuid-a", "sig1")),
	}
	second := []feishu.FormWidget{
		attWidget("发票", "attachmentV2", driveURL("12345", "1799999999", "1800099999")),
		attWidget("付款记录", "attachmentV2", approvalURL("20260930", "777", "uuid-a", "sig2")),
	}
	a, b := FormFingerprint(first), FormFingerprint(second)
	if a == "" {
		t.Fatal("指纹不该为空：表单里有附件")
	}
	if a != b {
		t.Fatalf("签名变了不该改指纹：%s vs %s", a, b)
	}
}

// 本人补了一张发票 → 指纹必须变（这正是那两行僵尸「缺件」需要的判据）。
func TestFormFingerprintChangesWhenAttachmentAdded(t *testing.T) {
	before := []feishu.FormWidget{
		// 代建单：只有预填的付款截图
		attWidget("付款记录", "attachmentV2", approvalURL("20260930", "777", "uuid-a", "sig")),
	}
	after := []feishu.FormWidget{
		attWidget("付款记录", "attachmentV2", approvalURL("20260930", "777", "uuid-a", "sig")),
		attWidget("发票", "attachmentV2", driveURL("12345", "1792000000", "1792100000")),
		attWidget("订单截图", "attachmentV2", driveURL("54321", "1792000000", "1792100000")),
	}
	if FormFingerprint(before) == FormFingerprint(after) {
		t.Fatal("补了发票/订单截图，指纹必须变")
	}
}

// 换了一张票（同槽位、不同文件）也要变。
func TestFormFingerprintChangesWhenAttachmentReplaced(t *testing.T) {
	one := []feishu.FormWidget{attWidget("发票", "attachmentV2", driveURL("11111", "1", "2"))}
	two := []feishu.FormWidget{attWidget("发票", "attachmentV2", driveURL("22222", "1", "2"))}
	if FormFingerprint(one) == FormFingerprint(two) {
		t.Fatal("换了文件，指纹必须变")
	}
}

// 没附件 → 空指纹（调用方约定：空串永不触发重抽）。
func TestFormFingerprintEmpty(t *testing.T) {
	cases := map[string][]feishu.FormWidget{
		"没有控件":   nil,
		"附件值为空":  {attWidget("发票", "attachmentV2")},
		"只有文本控件": {{Name: "名称", Type: "input", Value: json.RawMessage(`"x"`)}},
	}
	for name, ws := range cases {
		if got := FormFingerprint(ws); got != "" {
			t.Errorf("%s：指纹应为空，得到 %q", name, got)
		}
	}
}

func TestNeedReextract(t *testing.T) {
	cases := []struct {
		stored, current string
		want            bool
	}{
		{"", "", false},       // 没抽过、表单也没附件 → 不抽
		{"", "abc", true},     // 没抽过、表单有附件 → 抽
		{"abc", "", false},    // 附件被删空 → 不抽（没东西可抽）
		{"abc", "abc", false}, // 一模一样 → 不抽
		{"abc", "abd", true},  // 附件变过 → 抽
	}
	for _, c := range cases {
		if got := NeedReextract(c.stored, c.current); got != c.want {
			t.Errorf("NeedReextract(%q,%q)=%v，期望 %v", c.stored, c.current, got, c.want)
		}
	}
}

// 有一次下载/识别失败 → 这次不算"看过"，指纹不落库（下次还会重抽，能自愈）。
func TestHasErrorFile(t *testing.T) {
	cases := []struct {
		name  string
		files []FileMeta
		want  bool
	}{
		{"全成功", []FileMeta{{Status: "OK"}}, false},
		{"有跳过（不支持的类型）", []FileMeta{{Status: "OK"}, {Status: "SKIPPED"}}, false},
		{"重复拦截不算失败", []FileMeta{{Status: "OK"}, {Status: "DUPLICATE"}}, false},
		{"有失败", []FileMeta{{Status: "OK"}, {Status: "ERROR"}}, true},
		{"没有文件", nil, false},
	}
	for _, c := range cases {
		if got := hasErrorFile(c.files); got != c.want {
			t.Errorf("%s：hasErrorFile=%v，期望 %v", c.name, got, c.want)
		}
	}
}

func TestAuthcodeFileID(t *testing.T) {
	id := "12345"
	if got := authcodeFileID(authcode(id, "1", "2")); got != id {
		t.Errorf("标准 base64 应解出 %s，得到 %q", id, got)
	}
	if got := authcodeFileID("hash_hash_ID:" + id + "_1_2_V3"); got != id {
		t.Errorf("未编码形态应解出 %s，得到 %q", id, got)
	}
	if got := authcodeFileID("不是-base64-也不是明文"); got != "" {
		t.Errorf("解不出来应返回空串，得到 %q", got)
	}
}

// 控件名进指纹：同一个文件从「发票」挪到「订单截图」算改过（免得漏抽）。
func TestFormFingerprintIncludesControlName(t *testing.T) {
	a := []feishu.FormWidget{attWidget("发票", "attachmentV2", driveURL("11111", "1", "2"))}
	b := []feishu.FormWidget{attWidget("订单截图", "attachmentV2", driveURL("11111", "1", "2"))}
	if FormFingerprint(a) == FormFingerprint(b) {
		t.Fatal("换了槽位，指纹应跟着变")
	}
}

// 多张同槽位（一格里几张图）也要区分张数。
func TestFormFingerprintCountsAttachments(t *testing.T) {
	a := []feishu.FormWidget{attWidget("订单截图", "attachmentV2", driveURL("11111", "1", "2"))}
	b := []feishu.FormWidget{attWidget("订单截图", "attachmentV2",
		driveURL("11111", "1", "2"), driveURL("22222", "1", "2"))}
	if FormFingerprint(a) == FormFingerprint(b) {
		t.Fatal("多了一张订单截图，指纹应跟着变")
	}
}
