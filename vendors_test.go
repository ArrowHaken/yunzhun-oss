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
请处理。另有 obs://yz-csn/RPcsn260416A1611232-102。`
	pats := []string{`oss://[A-Za-z0-9._\-/]+`, `https?://[A-Za-z0-9.\-]*aliyuncs\.com[^\s"<>，。]*`}
	got := ExtractAddresses(body, pats)
	if len(got) != 2 {
		t.Fatalf("expected 2, got %v", got)
	}
	obsPats := []string{`obs://[A-Za-z0-9._\-/]+`}
	obs := ExtractAddresses(body, obsPats)
	if len(obs) != 1 || obs[0] != "obs://yz-csn/RPcsn260416A1611232-102" {
		t.Fatalf("obs got %v", obs)
	}
}

func TestXingyuanOBSTrailingSlashAndATACRefs(t *testing.T) {
	task := &Task{
		ID:      "0ad47d8791ae131b71f2c0edaeff53ef28690cbe321c4dcaae79037f54653778",
		Vendor:  "xingyuan",
		Address: "obs://yz-csn/RPcsn261103A11642147-21/RPcsn261103A11642147-21",
		Creds:   &RuntimeCreds{OBSAccessKey: "AKTEST", OBSSecretKey: "SKTEST"},
	}
	s := VendorServerCfg{
		Workdir:            "/share/home/guests04/auto_deliver/raw/xingyuan",
		Obsutil:            "/share/home/guests04/bin/obsutil",
		ObsEndpoint:        "obs.cn-east-3.myhuaweicloud.com",
		UseMailCredentials: true,
		MD5File:            "md5.txt",
		VerifySubdir:       "auto",
	}
	script, err := taskScript(task, s, task.Address, "", "att1234567890")
	if err != nil {
		t.Fatalf("taskScript failed: %v", err)
	}
	wantSub := "cp -r 'obs://yz-csn/RPcsn261103A11642147-21/RPcsn261103A11642147-21/' ./ -f"
	if !containsSubstr(script, wantSub) {
		t.Fatalf("expected trailing slash OBS prefix %q in script, got:\n%s", wantSub, script)
	}
	humanATAC, err := ResolveReference("Homo_sapiens", "atac", nil)
	if err != nil || humanATAC != "/share/database/genome/Homo_sapiens/atac/10x/refdata-cellranger-arc-GRCh38-2020-A-2.0.0" {
		t.Fatalf("unexpected human ATAC ref: %q err=%v", humanATAC, err)
	}
	mouseATAC, err := ResolveReference("Mus_musculus", "atac", nil)
	if err != nil || mouseATAC != "/share/database/genome/Mus_musculus/atac/10x/refdata-cellranger-arc-mm10-2020-A-2.0.0" {
		t.Fatalf("unexpected mouse ATAC ref: %q err=%v", mouseATAC, err)
	}
}

func containsSubstr(haystack, needle string) bool {
	return len(needle) == 0 || (len(haystack) >= len(needle) && (func() bool {
		for i := 0; i+len(needle) <= len(haystack); i++ {
			if haystack[i:i+len(needle)] == needle {
				return true
			}
		}
		return false
	})())
}
