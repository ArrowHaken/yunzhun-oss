package main

import "testing"

func TestReplaceOssDirLine(t *testing.T) {
	tpl := `# comment
oss-dir oss://old-bucket/old-path
other=keep
oss-dir=/path/eq
oss-dir: /path/colon
# oss-dir commented
`
	out, n := replaceOssDirLine(tpl, "oss-dir", "oss://new-bucket/NEW")
	if n != 3 {
		t.Fatalf("expected 3 replacements, got %d\n%s", n, out)
	}
	want := `# comment
oss-dir oss://new-bucket/NEW
other=keep
oss-dir=oss://new-bucket/NEW
oss-dir: oss://new-bucket/NEW
# oss-dir commented
`
	if out != want {
		t.Fatalf("mismatch:\nGOT:\n%s\nWANT:\n%s", out, want)
	}
}

func TestExtractAddresses(t *testing.T) {
	body := `您好，数据已上传至 oss://new-bucket/RP123456/ 和 https://bucket.oss-cn.aliyuncs.com/x?y=z，
请处理。另有 obs://demo-seq-bucket/RPdemo2604160001-02。`
	pats := []string{`oss://[A-Za-z0-9._\-/]+`, `https?://[A-Za-z0-9.\-]*aliyuncs\.com[^\s"<>，。]*`}
	got := ExtractAddresses(body, pats)
	if len(got) != 2 {
		t.Fatalf("expected 2, got %v", got)
	}
	obsPats := []string{`obs://[A-Za-z0-9._\-/]+`}
	obs := ExtractAddresses(body, obsPats)
	if len(obs) != 1 || obs[0] != "obs://demo-seq-bucket/RPdemo2604160001-02" {
		t.Fatalf("obs got %v", obs)
	}
}
