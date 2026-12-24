package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/md5"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func buildTestXLSX(t *testing.T, rows [][]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	var ss strings.Builder
	ss.WriteString(`<?xml version="1.0" encoding="UTF-8"?><sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">`)
	idxMap := map[string]int{}
	idx := 0
	var sheet strings.Builder
	sheet.WriteString(`<?xml version="1.0" encoding="UTF-8"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>`)
	for r, row := range rows {
		fmt.Fprintf(&sheet, `<row r="%d">`, r+1)
		for _, cell := range row {
			sid, ok := idxMap[cell]
			if !ok {
				sid = idx
				idxMap[cell] = sid
				idx++
				fmt.Fprintf(&ss, `<si><t>%s</t></si>`, cell)
			}
			fmt.Fprintf(&sheet, `<c t="s"><v>%d</v></c>`, sid)
		}
		sheet.WriteString(`</row>`)
	}
	sheet.WriteString(`</sheetData></worksheet>`)
	ss.WriteString(`</sst>`)
	w1, _ := zw.Create("xl/sharedStrings.xml")
	w1.Write([]byte(ss.String()))
	w2, _ := zw.Create("xl/worksheets/sheet1.xml")
	w2.Write([]byte(sheet.String()))
	zw.Close()
	return buf.Bytes()
}

func TestSampleCodeRulesAndOANormalization(t *testing.T) {
	cases := []struct {
		raw      string
		oa       string
		role     string
		platform string
	}{
		{"AM3H200", "H200", "gex", "10x"},
		{"H102", "H102", "gex", "10x"},
		{"AM3PH200", "PH200", "protein", "10x"},
		{"AM3HX599", "HX599", "gex", "10x"},
		{"AM3PHX599", "PHX599", "protein", "10x"},
		{"AM5CF100", "CF100", "gex", "10x"},
		{"AM5TF100", "TF100", "tcr", "10x"},
		{"AM5BF100", "BF100", "bcr", "10x"},
		{"AM5PF100", "PF100", "protein", "10x"},
		{"AM5RF100", "RF100", "crispr", "10x"},
		{"AM5CFX486", "CFX486", "gex", "10x"},
		{"AM5TFX486", "TFX486", "tcr", "10x"},
		{"AM5BFX486", "BFX486", "bcr", "10x"},
		{"AM5PFX486", "PFX486", "protein", "10x"},
		{"AM5RFX486", "RFX486", "crispr", "10x"},
		{"AT42", "AT42", "atac", "10x"},
		{"MA18A", "MA18A", "multiome_atac", "10x"},
		{"MA18G", "MA18G", "multiome_gex", "10x"},
		{"Fix7", "Fix7", "flex", "10x"},
		{"CMGI1062", "CMGI1062", "huada_cdna", "huada"},
		{"OMGI1062", "OMGI1062", "huada_oligo", "huada"},
		{"HAT9", "HAT9", "huada_atac", "huada"},
	}
	for _, tc := range cases {
		info, ok := ParseSampleCode(tc.raw)
		if !ok {
			t.Fatalf("failed to parse %s", tc.raw)
		}
		if info.OANormalizedID != tc.oa || info.LibraryRole != tc.role || info.Platform != tc.platform {
			t.Fatalf("%s => got %+v, want oa=%s role=%s platform=%s", tc.raw, info, tc.oa, tc.role, tc.platform)
		}
	}
	// Glued table cell digits (e.g. AM5CFX486 + 691586224 Raw_Read) must be rejected.
	if _, ok := ParseSampleCode("AM5CFX486691586224104"); ok {
		t.Fatal("accepted glued table numeric sample code")
	}
}

func TestRealWorldEmailPatternsAndQuoteStripping(t *testing.T) {
	cfg := testConfig(t)
	cfg.Vendors["novogene"].SenderDomains = []string{"novogene.com"}
	cfg.Vendors["novogene"].AllowForwardDomains = []string{"company.example.com"}
	cfg.Vendors["xingyuan"].SenderDomains = []string{"astrocyte-tech.com"}
	cfg.Vendors["xingyuan"].AllowForwardDomains = []string{"company.example.com"}
	cfg.Vendors["xingyuan"].Server.UseMailCredentials = true
	cfg.Vendors["haplox"] = &VendorCfg{
		Enabled:             true,
		SenderDomains:       []string{"haplox.com"},
		AllowForwardDomains: []string{"company.example.com"},
		Server: VendorServerCfg{
			DownloadRoot: "/share/home/guests04/raw/haplox",
			Rayfile:      "/share/apps/huada/fasttrans/rayfile-c",
			AllowedHosts: []string{"ksefile.hpccube.com"},
		},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}

	// 1. Xingyuan forwarded email with OBS AK/SK + QC.xls (TSV)
	xingyuanMail := &Mail{
		UID:          "1508",
		UIDValidity:  1,
		SenderDomain: "company.example.com",
		Subject:      "转发：【数据交付】实验负责人-4例样本-RPdemo2611030001-13",
		BodyText: `这个是星源未来交付数据给我们的邮件
----------转发的邮件信息----------
发件人：科研项目管理<support@astrocyte-tech.com>
日期：2026年12月4日 周五 14:22
主题：【数据交付】4例样本
本次数据华为云桶交付，
User Name：demo-seq-bucket Access Key Id： FAKEAK1234567890ABCD Secret Access Key： FakeSecretKey1234567890abcdefghijKLMNOPQ 访问路径obs://demo-seq-bucket/RPdemo2611030001-13/RPdemo2611030001-13/`,
		Attachments: []Attachment{{
			Filename: "QC.xls",
			Data:     []byte("Sample\tRaw_Read\tRaw_Base(G)\tQ20\tQ30\nAM5CFX486\t100\t104.43\t98\t95\nAM5CFX487\t100\t99.33\t98\t94\n"),
		}},
	}
	groups, err := ClassifyAll(xingyuanMail, cfg.Vendors)
	if err != nil || len(groups) != 1 || groups[0].Vendor != "xingyuan" {
		t.Fatalf("xingyuan classify failed: %v %+v", err, groups)
	}
	meta := ParseMailMetadata(xingyuanMail)
	if len(meta.Samples) != 2 || meta.Samples[0].RawID != "AM5CFX486" || meta.EstimatedGB < 200 {
		t.Fatalf("xingyuan meta mismatch: %+v", meta)
	}
	creds := meta.Creds["obs://demo-seq-bucket/RPdemo2611030001-13/RPdemo2611030001-13"]
	if creds.OBSAccessKey != "FAKEAK1234567890ABCD" || creds.OBSSecretKey != "FakeSecretKey1234567890abcdefghijKLMNOPQ" {
		t.Fatalf("xingyuan creds missing: %+v", creds)
	}

	// 2. Haplox supplement reply mail (must ignore quoted 183G old command and keep only 33G new command)
	haploxSupMail := &Mail{
		UID:          "1511",
		UIDValidity:  1,
		SenderDomain: "company.example.com",
		Subject:      "转发：补测数据交付通知-PSM-ZM202609240006-0002",
		BodyText: `这个也是海普交付数据给我们的邮件
----------转发的邮件信息----------
发件人：项目运营部<project@haplox.com>
日期：2026年11月28日 周六 11:34
收件人：lab-lead<lab-lead@company.example.com>
主题：补测数据交付通知-PSM-ZM202609240006-0002

您的项目原始数据已上传至云
快传下载命令：rayfile-c -a ksefile.hpccube.com -P 65245 -u fakeuser -w FakePass_Token123456 -no-meta -symbolic-links follow -retry 30 -retrytimeout 30 -o download -s '/共享目录/sz-hapdeliver/demo_org_gz/261127/PSM-ZM202609240006-0002' -d demo_org_gz/261127/PSM-ZM202609240006-0002
目录大小: 33G

发件人： 海普洛斯项目运营部
发送时间： 2026-11-25 16:07
收件人： project@company.example.com
主题： 数据交付通知-PSM-ZM202609240006-0002

快传下载命令：rayfile-c -a ksefile.hpccube.com -P 65245 -u fakeuser -w FakePass_Token123456 -no-meta -symbolic-links follow -retry 30 -retrytimeout 30 -o download -s '/共享目录/sz-hapdeliver/demo_org_gz/261125/PSM-ZM202609240006-0002' -d demo_org_gz/261125/PSM-ZM202609240006-0002
目录大小: 183G`,
		Attachments: []Attachment{{
			Filename: "补测数据质控报告-PSM-ZM202609240006-0002.xlsx",
			Data: buildTestXLSX(t, [][]string{
				{"Lib_Type", "Sample_ID", "Contract_ID"},
				{"华大C4-cDNA", "CMGI1062", "PSM-ZM202609240006-0002"},
				{"华大C4-oligo", "OMGI1062", "PSM-ZM202609240006-0002"},
				{"华大C4-oligo", "OMGI1065", "PSM-ZM202609240006-0002"},
			}),
		}},
	}
	groups, err = ClassifyAll(haploxSupMail, cfg.Vendors)
	if err != nil {
		t.Fatalf("haplox classify failed: %v", err)
	}
	if len(groups) != 1 || groups[0].Vendor != "haplox" || len(groups[0].Addresses) != 1 {
		t.Fatalf("expected exactly 1 haplox address (no quoted old path), got %+v", groups)
	}
	wantAddr := "rayfile://ksefile.hpccube.com:65245/共享目录/sz-hapdeliver/demo_org_gz/261127/PSM-ZM202609240006-0002"
	if groups[0].Addresses[0] != wantAddr {
		t.Fatalf("got %q, want %q", groups[0].Addresses[0], wantAddr)
	}
	hMeta := ParseMailMetadata(haploxSupMail)
	if !hMeta.IsSupplement || hMeta.EstimatedGB != 33 || len(hMeta.Samples) != 3 {
		t.Fatalf("haplox meta mismatch: %+v", hMeta)
	}

	// 3. Reject spoofed forwarder or injected rayfile host/path.
	badHostMail := &Mail{
		UID:          "999",
		SenderDomain: "haplox.com",
		BodyText:     "rayfile-c -a evil.example.com -P 65245 -u u -w pass1234 -o download -s '/a/b' -d out",
	}
	if _, err := ClassifyAll(badHostMail, cfg.Vendors); err == nil {
		t.Fatal("accepted non-allowlisted rayfile host")
	}
	injectedMail := &Mail{
		UID:          "998",
		SenderDomain: "haplox.com",
		BodyText:     "rayfile-c -a ksefile.hpccube.com -P 65245 -u u -w pass1234 -o download -s '/a/$(id)' -d out",
	}
	if _, err := ClassifyAll(injectedMail, cfg.Vendors); err == nil {
		t.Fatal("accepted shell-injected rayfile path")
	}
}

func TestOSSMultiVendorRoutingNovogeneVsJiema(t *testing.T) {
	cfg := testConfig(t)
	cfg.Vendors["novogene"].BucketAllowlist = []string{"novo-china-region"}
	cfg.Vendors["jiema"] = &VendorCfg{
		Enabled:         true,
		BucketAllowlist: []string{"jiema-bucket"},
		Server: VendorServerCfg{
			Ossutil:      "ossutil64",
			DownloadRoot: "/data/jiema",
			MD5File:      "MD5.txt",
		},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	g1, err := ClassifyAll(delivery("1", "oss://novo-china-region/proj1"), cfg.Vendors)
	if err != nil || len(g1) != 1 || g1[0].Vendor != "novogene" {
		t.Fatalf("expected novogene, got %v %v", g1, err)
	}
	g2, err := ClassifyAll(delivery("2", "oss://jiema-bucket/proj2"), cfg.Vendors)
	if err != nil || len(g2) != 1 || g2[0].Vendor != "jiema" {
		t.Fatalf("expected jiema, got %v %v", g2, err)
	}
	if _, err := ClassifyAll(delivery("3", "oss://unknown-bucket/proj3"), cfg.Vendors); err == nil {
		t.Fatal("accepted unmapped OSS bucket")
	}
}

func TestRedeliveryOnNewMailCreatesNewBatchTask(t *testing.T) {
	cfg := testConfig(t)
	cfg.Runtime.AllowRedeliveryOnNewMail = true
	t1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	m1 := &Mail{UID: "1", UIDValidity: 1, Date: t1.Format(time.RFC3339), Subject: "交付1", BodyText: "oss://bucket/shared-proj"}
	r := &fakeRemote{}
	mb := &fakeMailbox{mails: []*Mail{m1}}
	if err := runPipeline(context.Background(), cfg, mb, connector(r), false); err != nil {
		t.Fatal(err)
	}
	if r.runs != 1 {
		t.Fatalf("expected 1 run, got %d", r.runs)
	}
	// Newer mail referencing same OSS URI after completion triggers a new redelivery batch task.
	t2 := time.Now().UTC().Add(time.Hour)
	m2 := &Mail{UID: "2", UIDValidity: 1, Date: t2.Format(time.RFC3339), Subject: "补发2", BodyText: "oss://bucket/shared-proj"}
	mb.mails = []*Mail{m1, m2}
	if err := runPipeline(context.Background(), cfg, mb, connector(r), false); err != nil {
		t.Fatal(err)
	}
	if r.runs != 2 {
		t.Fatalf("expected redelivery to trigger 2nd run, got %d", r.runs)
	}
	st, err := LoadState(cfg.Runtime.StateFile)
	if err != nil || len(st.Tasks) != 2 {
		t.Fatalf("expected 2 distinct batch tasks, got %d (%v)", len(st.Tasks), err)
	}
}

func TestBuildRenamePlanCoversAllVendorNamingStyles(t *testing.T) {
	files := []string{
		"MD5.txt",
		"AM3HX599/AM3HX599-1.fq.gz",
		"AM3HX599/AM3HX599-2.fq.gz",
		"AM3HX600/AM3HX600_L1_1.fq.gz",
		"AM3HX600/AM3HX600_L1_2.fq.gz",
		"AM3HX600/AM3HX600_L2_1.fq.gz",
		"AM3HX600/AM3HX600_L2_2.fq.gz",
		"AM5CFX486_S99_L001_R1_001.fastq.gz",
		"AM5CFX486_S99_L001_R2_001.fastq.gz",
		"CMGI1062/261127_CMGI1062_1.fq.gz",
		"CMGI1062/261127_CMGI1062_2.fq.gz",
	}
	entries, skipped, err := BuildRenamePlan(files)
	if err != nil {
		t.Fatal(err)
	}
	if len(skipped) != 1 || skipped[0] != "MD5.txt" {
		t.Fatalf("unexpected skipped: %v", skipped)
	}
	if len(entries) != 10 {
		t.Fatalf("expected 10 renamed fastq entries, got %d", len(entries))
	}
	wantByOrig := map[string]string{
		"AM3HX599/AM3HX599-1.fq.gz":           "standardized/AM3HX599/AM3HX599_S1_L001_R1_001.fastq.gz",
		"AM3HX599/AM3HX599-2.fq.gz":           "standardized/AM3HX599/AM3HX599_S1_L001_R2_001.fastq.gz",
		"AM3HX600/AM3HX600_L2_2.fq.gz":        "standardized/AM3HX600/AM3HX600_S1_L002_R2_001.fastq.gz",
		"AM5CFX486_S99_L001_R1_001.fastq.gz":  "standardized/AM5CFX486/AM5CFX486_S1_L001_R1_001.fastq.gz",
		"CMGI1062/261127_CMGI1062_1.fq.gz":    "standardized/CMGI1062/CMGI1062_S1_L001_R1_001.fastq.gz",
	}
	gotByOrig := map[string]RenameEntry{}
	for _, e := range entries {
		if strings.Contains(e.StandardRelPath, " ") {
			t.Fatalf("space found in standardized name: %q", e.StandardRelPath)
		}
		gotByOrig[e.OriginalRelPath] = e
	}
	for orig, want := range wantByOrig {
		e, ok := gotByOrig[orig]
		if !ok || e.StandardRelPath != want {
			t.Fatalf("%s => got %q, want %q", orig, e.StandardRelPath, want)
		}
	}
	if gotByOrig["AM3HX599/AM3HX599-1.fq.gz"].OANormalizedID != "HX599" {
		t.Fatalf("expected OA ID HX599, got %+v", gotByOrig["AM3HX599/AM3HX599-1.fq.gz"])
	}
	script, err := buildRenameSymlinkScript("/share/home/guests04/deliveries/t1/a1", RenameManifest{Version: 1, Entries: entries})
	if err != nil || !strings.Contains(script, "ln -sfn --") || !strings.Contains(script, "rename-manifest.json") {
		t.Fatalf("bad rename script: %v %s", err, script)
	}
}

func TestTransientCredentialsNeverSerializedToState(t *testing.T) {
	st := newState()
	id := digest("creds-test")
	st.Tasks[id] = &Task{
		ID:      id,
		Vendor:  "xingyuan",
		Address: "obs://demo-seq-bucket/proj",
		Status:  taskPending,
		Creds: &RuntimeCreds{
			OBSAccessKey: "SECRET_AK_MUST_NOT_LEAK",
			OBSSecretKey: "SECRET_SK_MUST_NOT_LEAK",
			RayPassword:  "SECRET_RAY_MUST_NOT_LEAK",
		},
	}
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "SECRET_") {
		t.Fatalf("transient credentials leaked into state json: %s", string(raw))
	}
}

func TestDiskGuardAndAutoMultiDirMD5Shell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell execution tested on Linux/macOS")
	}
	s, task, root := jobFixture(t)
	s.RunScript = ""
	s.Workdir = ""
	s.VerifySubdir = "auto"
	s.CleanupFailedIncoming = true
	s.Ossutil = filepath.Join(t.TempDir(), "fake-ossutil")
	// Fake ossutil writes two per-sample subdirectories each with its own MD5.txt (Novogene style).
	script := fmt.Sprintf(`#!/bin/sh
set -eu
mkdir -p "$4/AM3HX599" "$4/AM3HX600"
printf 'aaa' > "$4/AM3HX599/AM3HX599-1.fq.gz"
printf '%x  AM3HX599-1.fq.gz\n' > "$4/AM3HX599/MD5.txt"
printf 'bbb' > "$4/AM3HX600/AM3HX600-1.fq.gz"
printf '%x  AM3HX600-1.fq.gz\n' > "$4/AM3HX600/MD5.txt"
`, md5.Sum([]byte("aaa")), md5.Sum([]byte("bbb")))
	if err := os.WriteFile(s.Ossutil, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	job, err := taskScriptWithRuntime(task, s, RuntimeCfg{MinFreeGB: 1, MaxRootUsageGB: 999999}, task.Address, "", "auto-ok")
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("sh", "-c", job).CombinedOutput()
	if err != nil {
		t.Fatalf("auto multi-dir MD5 failed: %v\n%s", err, out)
	}
	dest := resultDir(task, s, "auto-ok")
	if b, err := os.ReadFile(filepath.Join(dest, "AM3HX599", "AM3HX599-1.fq.gz")); err != nil || string(b) != "aaa" {
		t.Fatalf("missing published AM3HX599: %v %q", err, string(b))
	}
	if b, err := os.ReadFile(filepath.Join(dest, "AM3HX600", "AM3HX600-1.fq.gz")); err != nil || string(b) != "bbb" {
		t.Fatalf("missing published AM3HX600: %v %q", err, string(b))
	}
	// Disk guard should block with exit 71 when min_free_gb is impossibly high.
	jobQuota, err := taskScriptWithRuntime(task, s, RuntimeCfg{MinFreeGB: 999999999}, task.Address, "", "quota-block")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", jobQuota)
	outQuota, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected disk guard failure, got success: %s", outQuota)
	}
	if exitErr, ok := err.(*exec.ExitError); !ok || exitErr.ExitCode() != 71 {
		t.Fatalf("expected exit 71, got %v\n%s", err, outQuota)
	}
	_ = root
}

type noopCaptureRemote struct {
	ran int
}

func (r *noopCaptureRemote) Run(_ context.Context, cmd string, _ int) (*RunResult, error) {
	r.ran++
	if strings.Contains(cmd, "FakePass_Token123456") {
		return &RunResult{RC: 0, Stdout: "OUTPUT_DIR=/tmp/haplox_out\n"}, nil
	}
	return &RunResult{RC: 69, Stderr: "missing credentials in script"}, nil
}
func (r *noopCaptureRemote) ReadFile(_ context.Context, _ string) (string, error) { return "", nil }
func (r *noopCaptureRemote) WriteFile(_ context.Context, _, _ string) error       { return nil }
func (r *noopCaptureRemote) Close()                                               {}

func TestTransientCredsAutoRehydratedAfterTunnelOutage(t *testing.T) {
	cfg := testConfig(t)
	cfg.Runtime.DryRun = false
	cfg.Runtime.MaxAttempts = 2
	cfg.Vendors["haplox"] = &VendorCfg{
		Enabled:             true,
		SenderDomains:       []string{"haplox.com"},
		AllowForwardDomains: []string{"company.example.com"},
		Server: VendorServerCfg{
			DownloadRoot: "/share/home/guests04/raw/haplox",
			Rayfile:      "/share/apps/huada/fasttrans/rayfile-c",
			AllowedHosts: []string{"ksefile.hpccube.com"},
		},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	mbCfg := MailboxCfg{Host: "imap.example.com", Port: 993, User: "lab-lead@company.example.com", Folder: "INBOX"}
	hapMail := &Mail{
		UID:          "2847",
		UIDValidity:  1,
		SenderDomain: "haplox.com",
		Subject:      "数据交付通知-PSM-ZM202609240006-0004",
		Date:         time.Now().UTC().Format(time.RFC3339),
		BodyText:     "快传下载命令：rayfile-c -a ksefile.hpccube.com -P 65245 -u fakeuser -w FakePass_Token123456 -no-meta -symbolic-links follow -retry 30 -retrytimeout 30 -o download -s '/共享目录/sz-hapdeliver/demo_org_gz/261216/PSM-ZM202609240006-0004' -d 261216",
	}

	// Run 1: Jump-host tunnel is DOWN -> task saved to tasks.json without in-memory Creds, message recorded.
	src1 := &fakeMailbox{mails: []*Mail{hapMail}}
	err1 := runAccounts(context.Background(), cfg, []mailAccount{{cfg: mbCfg, source: src1}}, func() (Remote, error) {
		return nil, fmt.Errorf("dial tcp 127.0.0.1:10022: connect: connection refused")
	}, false)
	if err1 == nil {
		t.Fatal("expected SSH dial error during tunnel outage")
	}

	// Simulate the previously blocked state on disk ("missing transient rayfile credentials").
	stLoaded, err := LoadState(cfg.Runtime.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, tk := range stLoaded.Tasks {
		tk.Status = taskBlocked
		tk.Error = "haplox task missing transient rayfile credentials; re-run with -retry-failed to re-parse email"
	}
	if err := stLoaded.Save(cfg.Runtime.StateFile); err != nil {
		t.Fatal(err)
	}

	// Run 2: Tunnel is UP -> runAccounts automatically unblocks & re-fetches UID 2847 via PEEK to re-hydrate Creds and completes!
	src2 := &fakeMailbox{mails: []*Mail{hapMail}}
	rem := &noopCaptureRemote{}
	err2 := runAccounts(context.Background(), cfg, []mailAccount{{cfg: mbCfg, source: src2}}, func() (Remote, error) {
		return rem, nil
	}, false)
	if err2 != nil {
		t.Fatalf("expected auto-rehydration to succeed without -retry-failed, got: %v", err2)
	}
	if rem.ran != 1 {
		t.Fatalf("expected remote Run called once with rehydrated creds, got %d", rem.ran)
	}

	// Verify Haplox <SampleID>_R1_001.fastq.gz (without _S1_L001_) parses and renames cleanly.
	for _, fn := range []string{"PSM-ZM202609240006-0005/AM5CFX499_R1_001.fastq.gz", "PSM-ZM202609240006-0004/OMGI1099_R2_001.fastq.gz"} {
		pf, ok := ParseVendorFastq(fn)
		if !ok || (pf.SampleID != "AM5CFX499" && pf.SampleID != "OMGI1099") {
			t.Fatalf("ParseVendorFastq(%q) = %+v, ok=%v", fn, pf, ok)
		}
	}
}

type diskRecoverySimRemote struct {
	availGB      int
	usedGB       int
	downloadRuns int
}

func (r *diskRecoverySimRemote) Run(_ context.Context, cmd string, _ int) (*RunResult, error) {
	if strings.Contains(cmd, "df -BG --output=avail") && !strings.Contains(cmd, "exit 71") {
		return &RunResult{RC: 0, Stdout: fmt.Sprintf("%d\n%d\n", r.availGB, r.usedGB)}, nil
	}
	r.downloadRuns++
	if r.availGB < 3411 {
		return &RunResult{RC: 71, Stderr: fmt.Sprintf("insufficient free disk space on /share/raw/haplox: avail=%dG, required>=3411G", r.availGB)}, nil
	}
	if !strings.Contains(cmd, "FakePass_Token777") {
		return &RunResult{RC: 69, Stderr: "missing transient credentials on auto-resume"}, nil
	}
	return &RunResult{RC: 0, Stdout: "OUTPUT_DIR=/tmp/haplox_out\n"}, nil
}
func (r *diskRecoverySimRemote) ReadFile(_ context.Context, _ string) (string, error) { return "", nil }
func (r *diskRecoverySimRemote) WriteFile(_ context.Context, _, _ string) error       { return nil }
func (r *diskRecoverySimRemote) Close()                                               {}

func TestDiskHoldHysteresisAutoResumeAnd72hAlert(t *testing.T) {
	cfg := testConfig(t)
	cfg.Runtime.DryRun = false
	cfg.Runtime.MaxAttempts = 3
	cfg.Runtime.MinFreeGB = 3000
	cfg.Runtime.MaxRootUsageGB = 6000
	cfg.Runtime.SizeSafetyFactor = 0.75
	cfg.Vendors["haplox"] = &VendorCfg{
		Enabled:             true,
		SenderDomains:       []string{"haplox.com"},
		AllowForwardDomains: []string{"example.com"},
		Server: VendorServerCfg{
			DownloadRoot: "/share/raw/haplox",
			Rayfile:      "/share/apps/huada/fasttrans/rayfile-c",
			AllowedHosts: []string{"ksefile.hpccube.com"},
		},
	}
	t.Setenv("TEST_NOTIFY_PASS", "dummy-smtp-pass")
	cfg.Notify = &NotifyCfg{
		Enabled:          true,
		SMTPHost:         "smtp.example.com",
		SMTPPort:         465,
		SSL:              true,
		From:             "bot@example.com",
		PasswordEnv:      "TEST_NOTIFY_PASS",
		Recipients:       []string{"team@example.com"},
		AlertRecipients:  []string{"ops@example.com"},
		DiskHoldAlertHrs: 72,
		TimeoutSec:       10,
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}

	var sentAlerts int
	var lastAlertTo []string
	origSender := defaultSMTPSender
	defaultSMTPSender = func(_ context.Context, _ *NotifyCfg, _ string, rcpts []string, _ []byte) error {
		sentAlerts++
		lastAlertTo = append([]string(nil), rcpts...)
		return nil
	}
	defer func() { defaultSMTPSender = origSender }()

	mbCfg := MailboxCfg{Host: "imap.example.com", Port: 993, User: "inbox@example.com", Folder: "INBOX"}
	// 548 GB * 0.75 = 411 GB need -> raw floor 3411 GB, auto-resume hysteresis threshold 3511 GB.
	hapMail := &Mail{
		UID:          "2910",
		UIDValidity:  1,
		SenderDomain: "haplox.com",
		Subject:      "数据交付通知-PSM-ZM202609240006-0007",
		Date:         time.Now().UTC().Format(time.RFC3339),
		BodyText:     "目录大小：548.0GB\n快传下载命令：rayfile-c -a ksefile.hpccube.com -P 65245 -u fakeuser -w FakePass_Token777 -no-meta -symbolic-links follow -retry 30 -retrytimeout 30 -o download -s '/共享目录/sz-hapdeliver/client_gz/261223/PSM-ZM202609240006-0007' -d 261223",
	}

	// Cycle 1: /share has only 2794 GB -> hits rc=71 once, pauses in taskBlocked with Attempts=0 and DiskHeldSince set.
	rem := &diskRecoverySimRemote{availGB: 2794, usedGB: 4200}
	if err := runAccounts(context.Background(), cfg, []mailAccount{{cfg: mbCfg, source: &fakeMailbox{mails: []*Mail{hapMail}}}}, func() (Remote, error) {
		return rem, nil
	}, false); err != nil {
		t.Fatalf("expected disk hold to pause cleanly without fatal CLI error, got: %v", err)
	}
	if rem.downloadRuns != 1 {
		t.Fatalf("expected 1 download attempt before disk pause (no 3x retry loop), got %d", rem.downloadRuns)
	}
	st1, err := LoadState(cfg.Runtime.StateFile)
	if err != nil || len(st1.Tasks) != 1 {
		t.Fatalf("unexpected state after cycle 1: %v", err)
	}
	for _, tk := range st1.Tasks {
		if tk.Status != taskBlocked || tk.Attempts != 0 || tk.DiskHeldSince == "" {
			t.Fatalf("expected taskBlocked with Attempts=0 and DiskHeldSince set, got %+v", tk)
		}
		// Backdate DiskHeldSince by 73 hours to verify 72h fallback alert when still below hysteresis.
		tk.DiskHeldSince = time.Now().UTC().Add(-73 * time.Hour).Format(time.RFC3339)
	}
	if err := st1.Save(cfg.Runtime.StateFile); err != nil {
		t.Fatal(err)
	}

	// Cycle 2: /share cleaned slightly to 3450 GB (above 3411 GB raw floor, STILL below 3511 GB hysteresis) -> stays held, sends 72h alert once.
	rem.availGB = 3450
	if err := runAccounts(context.Background(), cfg, []mailAccount{{cfg: mbCfg, source: &fakeMailbox{mails: []*Mail{hapMail}}}}, func() (Remote, error) {
		return rem, nil
	}, false); err != nil {
		t.Fatalf("cycle 2 error: %v", err)
	}
	if rem.downloadRuns != 1 {
		t.Fatalf("expected 0 new download attempts while avail=3450G < 3511G hysteresis, got %d total", rem.downloadRuns)
	}
	if sentAlerts != 1 || len(lastAlertTo) != 1 || lastAlertTo[0] != "ops@example.com" {
		t.Fatalf("expected 1 alert sent to ops@example.com, got count=%d to=%v", sentAlerts, lastAlertTo)
	}

	// Cycle 3: /share cleaned to 7065 GB (>= 3511 GB) -> auto-unblocks, re-hydrates transient Rayfile password via PEEK, and completes!
	rem.availGB = 7065
	if err := runAccounts(context.Background(), cfg, []mailAccount{{cfg: mbCfg, source: &fakeMailbox{mails: []*Mail{hapMail}}}}, func() (Remote, error) {
		return rem, nil
	}, false); err != nil {
		t.Fatalf("cycle 3 auto-resume failed: %v", err)
	}
	if rem.downloadRuns != 2 {
		t.Fatalf("expected auto-resumed download to run once, got %d total", rem.downloadRuns)
	}
	st3, err := LoadState(cfg.Runtime.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, tk := range st3.Tasks {
		if tk.Status != taskDone || tk.DiskHeldSince != "" || tk.DiskAlertedAt != "" {
			t.Fatalf("expected taskDone with cleared DiskHeldSince/DiskAlertedAt, got %+v", tk)
		}
	}
}


