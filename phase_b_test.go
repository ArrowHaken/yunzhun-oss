package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestSampleRulesShorthandFXAndGrouping(t *testing.T) {
	cases := []struct {
		raw      string
		wantOA   string
		wantGEMX bool
		wantGrp  string
		wantRole string
	}{
		{"FX465", "FX465", true, "5GEMX-465", "gex"},
		{"F476", "F476", false, "5V2-476", "gex"},
		{"HX487", "HX487", true, "3GEMX-487", "gex"},
		{"H388", "H388", false, "3V3-388", "gex"},
		{"AM5CFX486", "CFX486", true, "5GEMX-486", "gex"},
		{"AM5TFX486", "TFX486", true, "5GEMX-486", "tcr"},
		{"AM5BFX486", "BFX486", true, "5GEMX-486", "bcr"},
		{"AM3HX599", "HX599", true, "3GEMX-599", "gex"},
		{"AM3PHX599", "PHX599", true, "3GEMX-599", "protein"},
		{"CMGI1065", "CMGI1065", false, "HUADA-1065", "huada_cdna"},
		{"OMGI1065", "OMGI1065", false, "HUADA-1065", "huada_oligo"},
		{"MA18A", "MA18A", false, "MA-18", "multiome_atac"},
		{"MA18G", "MA18G", false, "MA-18", "multiome_gex"},
	}
	for _, tc := range cases {
		info, ok := ParseSampleCode(tc.raw)
		if !ok {
			t.Fatalf("ParseSampleCode(%q) failed", tc.raw)
		}
		if info.OANormalizedID != tc.wantOA || info.IsGEMX() != tc.wantGEMX || info.SampleGroupKey() != tc.wantGrp || info.LibraryRole != tc.wantRole {
			t.Fatalf("%s: got oa=%s gemx=%v grp=%s role=%s; want oa=%s gemx=%v grp=%s role=%s",
				tc.raw, info.OANormalizedID, info.IsGEMX(), info.SampleGroupKey(), info.LibraryRole,
				tc.wantOA, tc.wantGEMX, tc.wantGrp, tc.wantRole)
		}
	}
}

func TestMetadataProvidersAndGenomeResolution(t *testing.T) {
	// 1. Default 2020-A / Huada genome resolution
	ref, err := ResolveReference("人", "gex", nil)
	if err != nil || !strings.HasSuffix(ref, "refdata-gex-GRCh38-2020-A") {
		t.Fatalf("human gex ref got %q err=%v", ref, err)
	}
	ref, err = ResolveReference("小鼠", "gex", nil)
	if err != nil || !strings.HasSuffix(ref, "refdata-gex-mm10-2020-A") {
		t.Fatalf("mouse gex ref got %q err=%v", ref, err)
	}
	ref, err = ResolveReference("Homo sapiens", "huada_rna", nil)
	if err != nil || !strings.HasSuffix(ref, "huada/gencode.v32") {
		t.Fatalf("human huada ref got %q err=%v", ref, err)
	}
	if _, err := ResolveReference("Rattus_norvegicus", "gex", nil); err == nil {
		t.Fatal("expected unknown species without override to fail closed")
	}
	overrides := map[string]GenomeRefs{
		"大鼠": {GEX: "/share/database/genome/Rattus/gex"},
	}
	if ref, err := ResolveReference("rat", "gex", overrides); err != nil || ref != "/share/database/genome/Rattus/gex" {
		t.Fatalf("rat override got %q err=%v", ref, err)
	}

	// 2. Local YAML metadata provider
	dir := t.TempDir()
	metaYAML := filepath.Join(dir, "meta.yaml")
	err = os.WriteFile(metaYAML, []byte(`
default_species: mouse
samples:
  AM3HX599:
    species: 人
    force_cells: 9000
  CFX486:
    force_cells: 7500
`), 0600)
	if err != nil {
		t.Fatal(err)
	}
	localP, err := LoadLocalMetadataProvider(metaYAML)
	if err != nil {
		t.Fatal(err)
	}
	m, ok, err := localP.Lookup(context.Background(), "AM3HX599", "HX599")
	if err != nil || !ok || m.Species != "Homo_sapiens" || m.ForceCells != 9000 {
		t.Fatalf("local lookup AM3HX599: %+v ok=%v err=%v", m, ok, err)
	}

	// 3. Mock Yunzhun light OA provider (with voided filtering and multi-library expected_roles)
	oaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/state" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("x-yz-inner") != "secret-inner-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"ORDERS": [{"id": "O1", "client": "中山医院"}],
			"ORD": {"O1": {"order": {"species": "人", "kittype": "10X 5端 v3（GEMX）"}}},
			"SAMPLES": [{"id": "S1", "oid": "O1", "name": "Tumor-1"}],
			"LIBRARIES": [
				{"id": "L1", "sid": "S1", "oid": "O1", "no": "CFX486", "voided": false},
				{"id": "L2", "sid": "S1", "oid": "O1", "no": "TFX486", "voided": false},
				{"id": "L3", "sid": "S1", "oid": "O1", "no": "BFX486", "voided": false},
				{"id": "L4", "sid": "S1", "oid": "O1", "no": "PFX486", "voided": true}
			],
			"D": {"S1": {"dissoc": {"grade": "b"}}}
		}`))
	}))
	defer oaSrv.Close()

	oaP := NewYunzhunOAMetadataProvider(oaSrv.URL, "secret-inner-token", oaSrv.Client())
	oaMeta, ok, err := oaP.Lookup(context.Background(), "AM5CFX486", "CFX486")
	if err != nil || !ok {
		t.Fatalf("OA lookup failed: ok=%v err=%v", ok, err)
	}
	if oaMeta.Species != "Homo_sapiens" || oaMeta.Grade != "B" || oaMeta.ClientName != "中山医院" {
		t.Fatalf("unexpected OA meta: %+v", oaMeta)
	}
	if strings.Join(oaMeta.ExpectedRoles, ",") != "bcr,gex,tcr" {
		t.Fatalf("expected non-voided roles [bcr,gex,tcr], got %v", oaMeta.ExpectedRoles)
	}
	// Voided PFX486 must not resolve.
	if _, ok, err := oaP.Lookup(context.Background(), "AM5PFX486", "PFX486"); err != nil || ok {
		t.Fatalf("voided library should not resolve: ok=%v err=%v", ok, err)
	}

	// 4. Chained provider: local force_cells overrides, OA fills species + expected_roles + grade.
	localNoDefault := &LocalMetadataProvider{
		byKey: map[string]SampleMetadata{
			"CFX486": {SampleID: "CFX486", ForceCells: 7500, Source: "local"},
		},
	}
	chained := &ChainedMetadataProvider{Providers: []MetadataProvider{localNoDefault, oaP}}
	cm, ok, err := chained.Lookup(context.Background(), "AM5CFX486", "CFX486")
	if err != nil || !ok {
		t.Fatalf("chained lookup failed: ok=%v err=%v", ok, err)
	}
	if cm.ForceCells != 7500 || cm.Species != "Homo_sapiens" || cm.Grade != "B" || len(cm.ExpectedRoles) != 3 {
		t.Fatalf("unexpected chained meta: %+v", cm)
	}
}

func TestAnalysisStateCrossBatchAssembly(t *testing.T) {
	st := newAnalysisState()

	// Batch 1: Haplox delivers CMGI1065 only (missing OMGI1065).
	m1 := RenameManifest{
		Version:     1,
		TaskID:      "task1",
		Vendor:      "haplox",
		DeliveryDir: "/share/home/guests04/raw/haplox/batch1",
		Entries: []RenameEntry{
			{SampleID: "CMGI1065", Read: "R1", StandardRelPath: "standardized/CMGI1065/CMGI1065_S1_L001_R1_001.fastq.gz"},
			{SampleID: "CMGI1065", Read: "R2", StandardRelPath: "standardized/CMGI1065/CMGI1065_S1_L001_R2_001.fastq.gz"},
		},
	}
	if _, err := st.IngestManifest(m1, "/batch1/rename-manifest.json"); err != nil {
		t.Fatal(err)
	}
	g := st.Groups["HUADA-1065"]
	if g == nil || g.Status != analysisWaitingLibs || strings.Join(g.MissingRoles, ",") != "huada_oligo" {
		t.Fatalf("expected waiting_libraries missing huada_oligo, got %+v", g)
	}

	// Batch 2 (3 days later): Haplox supplement delivers OMGI1065.
	m2 := RenameManifest{
		Version:     1,
		TaskID:      "task2",
		Vendor:      "haplox",
		DeliveryDir: "/share/home/guests04/raw/haplox/batch2",
		Entries: []RenameEntry{
			{SampleID: "OMGI1065", Read: "R1", StandardRelPath: "standardized/OMGI1065/OMGI1065_S1_L001_R1_001.fastq.gz"},
			{SampleID: "OMGI1065", Read: "R2", StandardRelPath: "standardized/OMGI1065/OMGI1065_S1_L001_R2_001.fastq.gz"},
		},
	}
	if _, err := st.IngestManifest(m2, "/batch2/rename-manifest.json"); err != nil {
		t.Fatal(err)
	}
	if g.Status != analysisWaitingMeta || len(g.MissingRoles) != 0 {
		t.Fatalf("expected waiting_metadata with 0 missing roles, got status=%s missing=%v", g.Status, g.MissingRoles)
	}

	// Attach species metadata -> ready!
	g.Metadata = &SampleMetadata{Species: "Homo_sapiens"}
	g.RecomputeReadiness()
	if g.Status != analysisReady {
		t.Fatalf("expected ready, got %s", g.Status)
	}

	// Idempotent re-ingest of same manifest path does not duplicate dirs.
	if n, err := st.IngestManifest(m2, "/batch2/rename-manifest.json"); err != nil || n != 0 {
		t.Fatalf("expected idempotent 0 touched, got n=%d err=%v", n, err)
	}
}

func TestPipelineRouterCommandsAndScripts(t *testing.T) {
	cfg := &AnalysisCfg{
		Enabled:            true,
		ArchiveRoot:        "/share/home/guests04/results",
		NodeWorkRoots:      map[string]string{"node01": "/share1/node-01/guests04/work"},
		LocalCores:         8,
		LocalMemGB:         64,
		NiceLevel:          10,
		CleanupWorkDir:     true,
		ForceCellsOnGradeB: 10000,
	}

	// 1. GEM-X (FX465) -> cellranger-9.0.1 WITH --create-bam=true + 2020-A + B-grade force-cells
	gFX := &SampleGroupRecord{
		GroupKey:  "5GEMX-465",
		DisplayID: "FX465",
		Platform:  "10x",
		IsGEMX:    true,
		Libraries: map[string]*LibraryDelivery{
			"gex": {SampleID: "FX465", Role: "gex", FastqDirs: []string{"/share/raw/standardized/FX465"}},
		},
		Metadata: &SampleMetadata{Species: "Homo_sapiens", Grade: "B"},
	}
	planFX, err := BuildPipelinePlan(gFX, cfg, "node01", "FX465_run1")
	if err != nil {
		t.Fatal(err)
	}
	cmdFX := strings.Join(planFX.CommandArgs, " ")
	if planFX.Pipeline != pipelineCellRangerCountV9 || !strings.Contains(cmdFX, "cellranger-9.0.1/cellranger count") ||
		!strings.Contains(cmdFX, "--create-bam=true") || !strings.Contains(cmdFX, "refdata-gex-GRCh38-2020-A") ||
		!strings.Contains(cmdFX, "--force-cells=10000") {
		t.Fatalf("unexpected FX465 plan: pipeline=%s cmd=%s", planFX.Pipeline, cmdFX)
	}

	// 2. Non-GEM-X (F476) -> cellranger-7.1.0 WITHOUT --create-bam + 2020-A
	gF := &SampleGroupRecord{
		GroupKey:  "5V2-476",
		DisplayID: "F476",
		Platform:  "10x",
		IsGEMX:    false,
		Libraries: map[string]*LibraryDelivery{
			"gex": {SampleID: "F476", Role: "gex", FastqDirs: []string{"/share/raw/standardized/F476"}},
		},
		Metadata: &SampleMetadata{Species: "Mus_musculus", Grade: "A"},
	}
	planF, err := BuildPipelinePlan(gF, cfg, "node01", "F476_run1")
	if err != nil {
		t.Fatal(err)
	}
	cmdF := strings.Join(planF.CommandArgs, " ")
	if planF.Pipeline != pipelineCellRangerCountV7 || !strings.Contains(cmdF, "cellranger-7.1.0/cellranger count") ||
		strings.Contains(cmdF, "--create-bam") || !strings.Contains(cmdF, "refdata-gex-mm10-2020-A") ||
		strings.Contains(cmdF, "--force-cells") {
		t.Fatalf("unexpected F476 plan: pipeline=%s cmd=%s", planF.Pipeline, cmdF)
	}

	// 3. 10x 5' GEM-X Multi (GEX + TCR + BCR) -> multi_config.csv with create-bam,true and [vdj]
	gMulti := &SampleGroupRecord{
		GroupKey:  "5GEMX-486",
		DisplayID: "AM5CFX486",
		Platform:  "10x",
		IsGEMX:    true,
		Libraries: map[string]*LibraryDelivery{
			"gex": {SampleID: "AM5CFX486", Role: "gex", FastqDirs: []string{"/share/raw/standardized/AM5CFX486"}},
			"tcr": {SampleID: "AM5TFX486", Role: "tcr", FastqDirs: []string{"/share/raw/standardized/AM5TFX486"}},
			"bcr": {SampleID: "AM5BFX486", Role: "bcr", FastqDirs: []string{"/share/raw/standardized/AM5BFX486"}},
		},
		Metadata: &SampleMetadata{Species: "Homo_sapiens"},
	}
	planMulti, err := BuildPipelinePlan(gMulti, cfg, "node01", "AM5CFX486_run1")
	if err != nil {
		t.Fatal(err)
	}
	csv := planMulti.AuxFiles["multi_config.csv"]
	if planMulti.Pipeline != pipelineCellRangerMultiV9 || !strings.Contains(csv, "create-bam,true") ||
		!strings.Contains(csv, "[vdj]") || !strings.Contains(csv, "VDJ-T") || !strings.Contains(csv, "VDJ-B") {
		t.Fatalf("unexpected multi plan: %s\ncsv:\n%s", planMulti.Pipeline, csv)
	}

	// 4. Huada 3' (CMGI + OMGI) -> dnbc4tools3.0
	gHuada := &SampleGroupRecord{
		GroupKey:  "HUADA-1065",
		DisplayID: "CMGI1065",
		Platform:  "huada",
		Libraries: map[string]*LibraryDelivery{
			"huada_cdna":  {SampleID: "CMGI1065", Role: "huada_cdna", FastqDirs: []string{"/share/b1/standardized/CMGI1065"}, R1Files: []string{"/share/b1/standardized/CMGI1065/CMGI1065_S1_L001_R1_001.fastq.gz"}, R2Files: []string{"/share/b1/standardized/CMGI1065/CMGI1065_S1_L001_R2_001.fastq.gz"}},
			"huada_oligo": {SampleID: "OMGI1065", Role: "huada_oligo", FastqDirs: []string{"/share/b2/standardized/OMGI1065"}, R1Files: []string{"/share/b2/standardized/OMGI1065/OMGI1065_S1_L001_R1_001.fastq.gz"}, R2Files: []string{"/share/b2/standardized/OMGI1065/OMGI1065_S1_L001_R2_001.fastq.gz"}},
		},
		Metadata: &SampleMetadata{Species: "Homo_sapiens"},
	}
	planHuada, err := BuildPipelinePlan(gHuada, cfg, "node01", "CMGI1065_run1")
	if err != nil {
		t.Fatal(err)
	}
	cmdHuada := strings.Join(planHuada.CommandArgs, " ")
	if planHuada.Pipeline != pipelineDNBC4ToolsRNA || !strings.Contains(cmdHuada, "dnbc4tools3.0/dnbc4tools rna run") ||
		!strings.Contains(cmdHuada, "--cDNAfastq1") || !strings.Contains(cmdHuada, "--oligofastq2") ||
		!strings.Contains(cmdHuada, "huada/gencode.v32") {
		t.Fatalf("unexpected huada plan: %s cmd=%s", planHuada.Pipeline, cmdHuada)
	}

	// 5. Render wrapper script verifies nice -n 10, clean sample ID (--id=FX465 without timestamp), read/write separation, and cleanup safety
	if !strings.Contains(cmdFX, "--id=FX465 ") {
		t.Fatalf("expected clean --id=FX465 without timestamp suffix, got %s", cmdFX)
	}
	script, err := RenderWrapperScript(planFX)
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{
		"nice -n 10",
		"OUT_ID='FX465'",
		"WORK_DIR='/share1/node-01/guests04/work/FX465_run1'",
		"ARCHIVE_DIR='/share/home/guests04/results/FX465'",
		"rm -rf -- \"$WORK_DIR\"",
		"outs/possorted_genome_bam.bam",
	} {
		if !strings.Contains(script, needle) {
			t.Fatalf("wrapper script missing %q", needle)
		}
	}
}

func TestSchedulerGuardrailsAndParsers(t *testing.T) {
	realQhost := `HOSTNAME                ARCH         NCPU NSOC NCOR NTHR  LOAD  MEMTOT  MEMUSE  SWAPTO  SWAPUS
----------------------------------------------------------------------------------------------
global                  -               -    -    -    -     -       -       -       -       -
master01                lx-amd64       12    2   32   64 14.79    1.5T  621.3G   50.0G   49.7G
node01                  lx-amd64       64    2   32   64 27.99 1006.4G  298.9G   50.0G    2.5G
node02                  lx-amd64       80    2   40   80 18.10 1006.2G  289.6G    3.5T    3.1G
`
	nodes := parseQhostOutput(realQhost)
	if len(nodes) != 3 {
		t.Fatalf("expected 3 nodes, got %d", len(nodes))
	}
	if nodes["master01"].MemTotalGB != 1536 || nodes["master01"].NTHR != 64 || nodes["master01"].MemAvailGB < 900 {
		t.Fatalf("unexpected master01 parse: %+v", nodes["master01"])
	}

	realQstat := `job-ID  prior   name       user         state submit/start at     queue                          slots ja-task-ID 
-----------------------------------------------------------------------------------------------------------------
  62659 0.55500 Cellranger guests04     r     12/10/2026 12:13:06 all.q@node01                       1        
  62660 0.55500 yz_HX599   guests04     Eqw   12/10/2026 12:14:00                                    1        
`
	jobs := parseQstatOutput(realQstat)
	if len(jobs) != 2 || jobs[0].JobID != "62659" || jobs[1].State != "Eqw" {
		t.Fatalf("unexpected qstat parse: %+v", jobs)
	}

	acfg := &AnalysisCfg{
		AllowedNodes:      []string{"node01", "node02"},
		MaxConcurrentJobs: 1,
		MaxNodeLoad:       40.0,
		MinNodeAvailMemGB: 160,
		MinShareFreeGB:    1024,
		MaxHomeUsageGB:    2800,
		MinWorkFreeGB:     300,
		DispatchWindow:    "22:00-08:00",
	}
	snap := &ClusterSnapshot{
		ActiveUserJobs: 0,
		ShareFreeGB:    6872,
		HomeUsageGB:    15,
		WorkFreeGB:     map[string]int64{"node01": 1500, "node02": 1200},
		Nodes:          nodes,
	}

	// Overnight window check: 14:00 blocked unless ignoreWindow=true.
	daytime := time.Date(2026, 12, 10, 14, 0, 0, 0, time.Local)
	nighttime := time.Date(2026, 12, 10, 23, 30, 0, 0, time.Local)
	if node, reason := EvaluateGuardrails(acfg, snap, daytime, false); node != "" || !strings.Contains(reason, "dispatch_window") {
		t.Fatalf("expected daytime window block, got node=%q reason=%q", node, reason)
	}
	// Picks lowest-load node (node02 load=18.10 < node01 load=27.99).
	if node, reason := EvaluateGuardrails(acfg, snap, nighttime, false); node != "node02" || reason != "" {
		t.Fatalf("expected node02 at night, got node=%q reason=%q", node, reason)
	}
	if node, reason := EvaluateGuardrails(acfg, snap, daytime, true); node != "node02" || reason != "" {
		t.Fatalf("expected ignoreWindow override to pass, got node=%q reason=%q", node, reason)
	}

	// Guardrail 1: concurrency cap.
	snap1 := *snap
	snap1.ActiveUserJobs = 1
	if node, reason := EvaluateGuardrails(acfg, &snap1, nighttime, false); node != "" || !strings.Contains(reason, "concurrency") {
		t.Fatalf("expected concurrency block, got node=%q reason=%q", node, reason)
	}

	// Guardrail 4: /share free < 1024G.
	snap2 := *snap
	snap2.ShareFreeGB = 800
	if node, reason := EvaluateGuardrails(acfg, &snap2, nighttime, false); node != "" || !strings.Contains(reason, "/share free") {
		t.Fatalf("expected /share free block, got node=%q reason=%q", node, reason)
	}

	// Guardrail 4: home usage >= 2800G.
	snap3 := *snap
	snap3.HomeUsageGB = 2850
	if node, reason := EvaluateGuardrails(acfg, &snap3, nighttime, false); node != "" || !strings.Contains(reason, "quota") {
		t.Fatalf("expected home quota block, got node=%q reason=%q", node, reason)
	}

	// Guardrail 2: both nodes too hot/low-mem -> blocked.
	snap4 := *snap
	snap4.Nodes = map[string]*NodeHealth{
		"node01": {Hostname: "node01", Load: 55.0, LoadValid: true, MemAvailGB: 500},
		"node02": {Hostname: "node02", Load: 10.0, LoadValid: true, MemAvailGB: 90},
	}
	if node, reason := EvaluateGuardrails(acfg, &snap4, nighttime, false); node != "" || !strings.Contains(reason, "guardrail[node]") {
		t.Fatalf("expected node guardrail block, got node=%q reason=%q", node, reason)
	}
}

type fakeSGERemote struct {
	files       map[string]string
	qhostOut    string
	qstatUser   string
	qstatAll    string
	qstatJOut   string
	shareFreeGB int64
	bamBytes    map[string]int64
	cleanedDirs []string
	nextJobID   int
	submitted   []string
}

func (f *fakeSGERemote) Run(_ context.Context, cmd string, _ int) (*RunResult, error) {
	switch {
	case strings.Contains(cmd, "===QHOST==="):
		sf := f.shareFreeGB
		if sf <= 0 {
			sf = 6800
		}
		out := fmt.Sprintf("===QHOST===\n%s\n===QSTAT_USER===\n%s\n===QSTAT_ALL===\n%s\n===SHARE_FREE_GB===\n%d\n===HOME_USAGE_GB===\n20\n===WORK_FREE_GB===\nnode01 1500\nnode02 1200\n",
			f.qhostOut, f.qstatUser, f.qstatAll, sf)
		return &RunResult{RC: 0, Stdout: out}, nil
	case strings.Contains(cmd, "-name '*.bam'") && strings.Contains(cmd, "-delete"):
		var b int64
		for dir, sz := range f.bamBytes {
			if strings.Contains(cmd, "'"+dir+"'") {
				b = sz
				f.cleanedDirs = append(f.cleanedDirs, dir)
				delete(f.bamBytes, dir)
				break
			}
		}
		return &RunResult{RC: 0, Stdout: fmt.Sprintf("%d\n", b)}, nil
	case strings.Contains(cmd, "qsub "):
		f.nextJobID++
		f.submitted = append(f.submitted, cmd)
		return &RunResult{RC: 0, Stdout: fmt.Sprintf("Your job %d (\"yz_test\") has been submitted\n", f.nextJobID)}, nil
	case strings.Contains(cmd, "qstat -j"):
		return &RunResult{RC: 0, Stdout: f.qstatJOut}, nil
	case strings.HasPrefix(cmd, "mkdir -p"):
		return &RunResult{RC: 0}, nil
	default:
		return &RunResult{RC: 0}, nil
	}
}

func (f *fakeSGERemote) ReadFile(_ context.Context, filename string) (string, error) {
	v, ok := f.files[filename]
	if !ok {
		return "", fmt.Errorf("not found: %s", filename)
	}
	return v, nil
}

func (f *fakeSGERemote) WriteFile(_ context.Context, filename, content string) error {
	if f.files == nil {
		f.files = map[string]string{}
	}
	f.files[filename] = content
	return nil
}

func (f *fakeSGERemote) Close() {}

func TestRunAnalysisCycleEndToEndMockSGE(t *testing.T) {
	dir := t.TempDir()
	manifestPath := "/share/home/guests04/raw/novogene/d1/standardized/rename-manifest.json"
	manifestJSON, _ := json.Marshal(RenameManifest{
		Version:     1,
		TaskID:      "t1",
		Vendor:      "novogene",
		DeliveryDir: "/share/home/guests04/raw/novogene/d1",
		Entries: []RenameEntry{
			{SampleID: "AM3HX599", Read: "R1", StandardRelPath: "standardized/AM3HX599/AM3HX599_S1_L001_R1_001.fastq.gz"},
			{SampleID: "AM3HX599", Read: "R2", StandardRelPath: "standardized/AM3HX599/AM3HX599_S1_L001_R2_001.fastq.gz"},
		},
	})

	remote := &fakeSGERemote{
		files: map[string]string{
			manifestPath: string(manifestJSON),
		},
		qhostOut: `HOSTNAME ARCH NCPU NSOC NCOR NTHR LOAD MEMTOT MEMUSE SWAPTO SWAPUS
node01 lx-amd64 64 2 32 64 12.5 1006.4G 200.0G 50G 0G
node02 lx-amd64 80 2 40 80 5.0 1006.2G 180.0G 50G 0G`,
		nextJobID: 70000,
	}

	cfg := &Config{
		SSH: SSHCfg{User: "guests04"},
		Analysis: &AnalysisCfg{
			Enabled:           true,
			StateFile:         filepath.Join(dir, "analysis.json"),
			SummaryFile:       filepath.Join(dir, "live-summary.json"),
			SGEUser:           "guests04",
			SGEQueue:          "all.q",
			AllowedNodes:       []string{"node01", "node02"},
			NodeWorkRoots:      map[string]string{"node01": "/share1/guests04/work", "node02": "/share1/guests04/work"},
			NodeWorkCheckPaths: map[string]string{"node01": "/share1/node-01/guests04", "node02": "/share1/node-02/guests04"},
			ArchiveRoot:        "/share/home/guests04/results",
			MaxConcurrentJobs: 1,
			MaxNodeLoad:       40,
			MinNodeAvailMemGB: 160,
			LocalCores:        8,
			LocalMemGB:        64,
			NiceLevel:         10,
			MinShareFreeGB:    1024,
			MaxHomeUsageGB:    2800,
			MinWorkFreeGB:     300,
			CleanupWorkDir:    true,
			MaxAttempts:       2,
		},
	}
	dlState := newState()
	dlState.Tasks[digest("t1")] = &Task{
		ID:              digest("t1"),
		Status:          taskDone,
		StandardizedDir: "/share/home/guests04/raw/novogene/d1/standardized",
	}
	metaP := &LocalMetadataProvider{DefaultSpecies: "Homo_sapiens"}

	// Cycle 1: ingest manifest -> hydrate species -> submit to lower-load node02.
	summary, err := RunAnalysisCycle(context.Background(), remote, cfg, dlState, AnalysisRunOptions{
		Metadata: metaP,
		Now:      time.Date(2026, 12, 10, 23, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("cycle 1 err: %v", err)
	}
	if len(remote.submitted) != 1 || !strings.Contains(remote.submitted[0], "hostname=node02") {
		t.Fatalf("expected 1 submission to node02, got %v", remote.submitted)
	}
	if summary.Counts[analysisSubmitted] != 1 || len(summary.ActiveJobs) != 1 || summary.ActiveJobs[0].SGEJobID != "70001" {
		t.Fatalf("unexpected cycle 1 summary: %+v", summary)
	}

	// Verify live-summary.json was written to disk.
	if _, err := os.Stat(cfg.Analysis.SummaryFile); err != nil {
		t.Fatalf("live-summary.json missing: %v", err)
	}

	// Cycle 2: simulate wrapper writing authoritative result.json -> reconciles to done.
	aState, err := LoadAnalysisState(cfg.Analysis.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	g := aState.Groups["3GEMX-599"]
	remote.files[g.ResultJSONPath] = fmt.Sprintf(`{
		"status": "done",
		"exit_code": 0,
		"group_key": "3GEMX-599",
		"display_id": "AM3HX599",
		"run_id": %q,
		"pipeline": "cellranger_count_v9",
		"archive_dir": %q,
		"finished_at": "2026-12-10T23:45:00Z",
		"deliverables": {"web_summary": %q, "bam": %q},
		"metrics": {"Estimated Number of Cells": "8,412"}
	}`, g.RunID, g.ArchiveDir, path.Join(g.ArchiveDir, "outs/web_summary.html"), path.Join(g.ArchiveDir, "outs/possorted_genome_bam.bam"))

	summary2, err := RunAnalysisCycle(context.Background(), remote, cfg, dlState, AnalysisRunOptions{
		Metadata: metaP,
		Now:      time.Date(2026, 12, 10, 23, 46, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("cycle 2 err: %v", err)
	}
	if summary2.Counts[analysisDone] != 1 || len(summary2.CompletedGroups) != 1 || summary2.CompletedGroups[0].Metrics["Estimated Number of Cells"] != "8,412" {
		t.Fatalf("unexpected cycle 2 summary: %+v", summary2)
	}
}

// TestWrapperScriptRealShellArchiveAndCleanup executes the rendered POSIX/bash wrapper
// end-to-end on Linux with a stub cellranger executable to verify read/write separation,
// atomic outs/ archival (excluding SC_RNA_COUNTER_CS/), metrics parsing, and workdir cleanup.
func TestWrapperScriptRealShellArchiveAndCleanup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX wrapper shell test runs on Linux")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	root := t.TempDir()
	fastqDir := filepath.Join(root, "share", "standardized", "FX465")
	refDir := filepath.Join(root, "share", "ref")
	workRoot := filepath.Join(root, "nvme", "work")
	archiveRoot := filepath.Join(root, "share", "results")
	if err := os.MkdirAll(fastqDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(refDir, 0755); err != nil {
		t.Fatal(err)
	}

	fakeCR := filepath.Join(root, "fake-cellranger")
	fakeBody := `#!/bin/bash
set -euo pipefail
run_id=""
for arg in "$@"; do
  case "$arg" in
    --id=*) run_id="${arg#--id=}" ;;
  esac
done
mkdir -p "$run_id/outs/filtered_feature_bc_matrix" "$run_id/SC_RNA_COUNTER_CS/big_tmp"
echo "big intermediate junk" > "$run_id/SC_RNA_COUNTER_CS/big_tmp/blob.bin"
echo "<html>ok</html>" > "$run_id/outs/web_summary.html"
echo "bam" > "$run_id/outs/possorted_genome_bam.bam"
printf 'Estimated Number of Cells,Mean Reads per Cell\n"1,234","45,678"\n' > "$run_id/outs/metrics_summary.csv"
`
	if err := os.WriteFile(fakeCR, []byte(fakeBody), 0755); err != nil {
		t.Fatal(err)
	}

	cfg := &AnalysisCfg{
		Enabled:        true,
		ArchiveRoot:    archiveRoot,
		NodeWorkRoots:  map[string]string{"node01": workRoot},
		LocalCores:     4,
		LocalMemGB:     32,
		NiceLevel:      5,
		CleanupWorkDir: true,
		Tools:          ToolPathsCfg{CellRanger9: fakeCR},
	}
	g := &SampleGroupRecord{
		GroupKey:  "5GEMX-465",
		DisplayID: "FX465",
		Platform:  "10x",
		IsGEMX:    true,
		Libraries: map[string]*LibraryDelivery{
			"gex": {SampleID: "FX465", Role: "gex", FastqDirs: []string{fastqDir}},
		},
		Metadata: &SampleMetadata{Species: "Homo_sapiens", CustomTranscriptome: refDir},
	}
	plan, err := BuildPipelinePlan(g, cfg, "node01", "FX465_shelltest")
	if err != nil {
		t.Fatal(err)
	}
	scriptText, err := RenderWrapperScript(plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(plan.ScriptDir, 0755); err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(plan.ScriptDir, "run.sh")
	if err := os.WriteFile(scriptPath, []byte(scriptText), 0755); err != nil {
		t.Fatal(err)
	}

	out, err := exec.Command("bash", scriptPath).CombinedOutput()
	if err != nil {
		t.Fatalf("wrapper script failed: %v\n%s", err, string(out))
	}

	// Verify deliverables archived cleanly and SC_RNA_COUNTER_CS was NOT archived.
	if _, err := os.Stat(filepath.Join(plan.ArchiveDir, "outs", "web_summary.html")); err != nil {
		t.Fatalf("missing archived web_summary.html: %v", err)
	}
	if _, err := os.Stat(filepath.Join(plan.ArchiveDir, "SC_RNA_COUNTER_CS")); !os.IsNotExist(err) {
		t.Fatalf("SC_RNA_COUNTER_CS must NOT be copied to archive_dir")
	}
	// Verify bulky intermediate WorkDir was deleted after verified archival.
	if _, err := os.Stat(plan.WorkDir); !os.IsNotExist(err) {
		t.Fatalf("WorkDir %s should have been cleaned up", plan.WorkDir)
	}
	// Verify result.json contains parsed metrics.
	raw, err := os.ReadFile(filepath.Join(plan.ArchiveDir, "result.json"))
	if err != nil {
		t.Fatalf("missing archive result.json: %v", err)
	}
	var rf JobResultFile
	if err := json.Unmarshal(raw, &rf); err != nil {
		t.Fatalf("invalid result.json: %v\n%s", err, string(raw))
	}
	if rf.Status != "done" || rf.ExitCode != 0 || rf.Metrics["Estimated Number of Cells"] != "1,234" {
		t.Fatalf("unexpected result.json: %+v", rf)
	}
}

type execLocalRemote struct{}

func (execLocalRemote) Run(ctx context.Context, cmd string, _ int) (*RunResult, error) {
	c := exec.CommandContext(ctx, "sh", "-c", cmd)
	var out, errBuf strings.Builder
	c.Stdout = &out
	c.Stderr = &errBuf
	err := c.Run()
	rc := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			rc = ee.ExitCode()
		} else {
			return nil, err
		}
	}
	return &RunResult{RC: rc, Stdout: out.String(), Stderr: errBuf.String()}, nil
}
func (execLocalRemote) ReadFile(_ context.Context, filename string) (string, error) {
	b, err := os.ReadFile(filename)
	return string(b), err
}
func (execLocalRemote) WriteFile(_ context.Context, filename, content string) error {
	return os.WriteFile(filename, []byte(content), 0600)
}
func (execLocalRemote) Close() {}

// TestXingyuanLowercaseHeaderMD5AndAutoRenameShell verifies the exact Xingyuan OBS layout:
// nested folder ./RPcsn.../ with lowercase md5.txt starting with "md5value\tfilename",
// subdirectories AM5CFX486..489, obs_endpoint flag, and auto-rename symlink generation.
func TestXingyuanLowercaseHeaderMD5AndAutoRenameShell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test runs on Linux")
	}
	root := t.TempDir()
	fakeOBS := filepath.Join(root, "fake-obsutil")
	script := `#!/bin/sh
set -eu
mkdir -p ./RPcsn261103/AM5CFX486 ./RPcsn261103/AM5CFX487
printf 'mouse-r1' > ./RPcsn261103/AM5CFX486/AM5CFX486_S99_L999_R1_001.fastq.gz
printf 'mouse-r2' > ./RPcsn261103/AM5CFX486/AM5CFX486_S99_L999_R2_001.fastq.gz
printf 'human-r1' > ./RPcsn261103/AM5CFX487/AM5CFX487_S99_L999_R1_001.fastq.gz
printf 'human-r2' > ./RPcsn261103/AM5CFX487/AM5CFX487_S99_L999_R2_001.fastq.gz
(
  cd ./RPcsn261103
  printf 'md5value\tfilename\r\n' > md5.txt
  md5sum AM5CFX486/* AM5CFX487/* >> md5.txt
)
`
	if err := os.WriteFile(fakeOBS, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}

	dlRoot := filepath.Join(root, "xingyuan_raw")
	cfg := &Config{
		SSH: SSHCfg{Host: "127.0.0.1", Port: 22, User: "guests04", KnownHosts: "/tmp/kh"},
		Vendors: map[string]*VendorCfg{
			"xingyuan": {
				Enabled: true,
				Server: VendorServerCfg{
					Workdir:            dlRoot,
					Obsutil:            fakeOBS,
					ObsEndpoint:        "obs.cn-east-3.myhuaweicloud.com",
					UseMailCredentials: true,
					VerifySubdir:       "auto",
					MD5File:            "MD5.txt",
					AutoRename:         true,
				},
			},
		},
		Runtime: RuntimeCfg{MaxAttempts: 1, CommandTimeoutSec: 60},
	}
	task := &Task{
		ID:      digest("xingyuan-1508"),
		Vendor:  "xingyuan",
		Address: "obs://demo-seq-bucket/RPcsn261103/RPcsn261103",
		Status:  taskPending,
		Creds:   &RuntimeCreds{OBSAccessKey: "AKTEST123456", OBSSecretKey: "SKTEST1234567890abcdef"},
	}
	res := executeTask(context.Background(), execLocalRemote{}, cfg, task)
	if !res.OK {
		t.Fatalf("executeTask failed: %s", res.Detail)
	}
	if res.StandardizedDir == "" || len(res.Samples) != 2 {
		t.Fatalf("expected 2 standardized samples, got dir=%q samples=%+v", res.StandardizedDir, res.Samples)
	}
	if _, err := os.Stat(filepath.Join(res.StandardizedDir, "AM5CFX486", "AM5CFX486_S1_L999_R1_001.fastq.gz")); err != nil {
		t.Fatalf("missing standardized symlink: %v", err)
	}
}

func buildTestSparseShimoXLSX(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	writeEntry := func(name, body string) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	writeEntry("xl/workbook.xml", `<?xml version="1.0" encoding="UTF-8"?>
<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">
  <sheets>
    <sheet name="5端" sheetId="1" r:id="rId1"/>
    <sheet name="华大平台" sheetId="2" r:id="rId2"/>
  </sheets>
</workbook>`)
	writeEntry("xl/_rels/workbook.xml.rels", `<?xml version="1.0" encoding="UTF-8"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="worksheet" Target="worksheets/sheet1.xml"/>
  <Relationship Id="rId2" Type="worksheet" Target="worksheets/sheet2.xml"/>
</Relationships>`)
	// Note sparse rows: only columns D (测序标号) and K/N (物种名称) are populated, omitting blank A..C and E..J!
	writeEntry("xl/worksheets/sheet1.xml", `<?xml version="1.0" encoding="UTF-8"?>
<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
  <sheetData>
    <row r="1"><c r="D1" t="inlineStr"><is><t>测序标号</t></is></c><c r="K1" t="inlineStr"><is><t>物种名称</t></is></c></row>
    <row r="3162"><c r="D3162" t="inlineStr"><is><t>FX486</t></is></c><c r="K3162" t="inlineStr"><is><t>小鼠</t></is></c></row>
    <row r="3163"><c r="D3163" t="inlineStr"><is><t>FX487</t></is></c><c r="K3163" t="inlineStr"><is><t>人</t></is></c></row>
  </sheetData>
</worksheet>`)
	writeEntry("xl/worksheets/sheet2.xml", `<?xml version="1.0" encoding="UTF-8"?>
<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
  <sheetData>
    <row r="1"><c r="D1" t="inlineStr"><is><t>测序标号</t></is></c><c r="N1" t="inlineStr"><is><t>物种名称</t></is></c></row>
    <row r="2"><c r="D2" t="inlineStr"><is><t>MGI1062</t></is></c><c r="N2" t="inlineStr"><is><t>斑马鱼</t></is></c></row>
  </sheetData>
</worksheet>`)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestShimoBaseIDAndSparseWorkbookLookup(t *testing.T) {
	cases := []struct {
		raw       string
		wantShimo string
	}{
		{"AM5CFX486", "FX486"},
		{"AM5TFX486", "FX486"},
		{"AM3PHX599", "HX599"},
		{"CMGI1062", "MGI1062"},
		{"OMGI1062", "MGI1062"},
		{"MA18A", "MA18"},
		{"AT410", "AT410"},
	}
	for _, tc := range cases {
		info, ok := ParseSampleCode(tc.raw)
		if !ok || info.ShimoBaseID() != tc.wantShimo {
			t.Fatalf("ParseSampleCode(%q).ShimoBaseID() = %q (ok=%v), want %q", tc.raw, info.ShimoBaseID(), ok, tc.wantShimo)
		}
	}

	dir := t.TempDir()
	xlsxPath := filepath.Join(dir, "shimo.xlsx")
	if err := os.WriteFile(xlsxPath, buildTestSparseShimoXLSX(t), 0600); err != nil {
		t.Fatal(err)
	}
	sp, err := LoadShimoTableMetadataProvider(xlsxPath)
	if err != nil {
		t.Fatal(err)
	}
	// Vendor ID AM5CFX486 must hit Shimo 5端 row FX486 -> Mus_musculus!
	m1, ok, err := sp.Lookup(context.Background(), "AM5CFX486", "CFX486")
	if err != nil || !ok || m1.Species != "Mus_musculus" {
		t.Fatalf("AM5CFX486 lookup got %+v ok=%v err=%v", m1, ok, err)
	}
	// Vendor ID CMGI1062 must hit Shimo 华大平台 row MGI1062 -> Danio_rerio, and fail-closed on genome resolution!
	m2, ok, err := sp.Lookup(context.Background(), "CMGI1062", "CMGI1062")
	if err != nil || !ok || m2.Species != "Danio_rerio" {
		t.Fatalf("CMGI1062 lookup got %+v ok=%v err=%v", m2, ok, err)
	}
	if _, rErr := ResolveReference(m2.Species, "huada_rna", nil); rErr == nil {
		t.Fatal("expected Danio_rerio without explicit genome_refs override to fail closed")
	}
}

func TestHoldUnknownMailSamplesAndBaselineAudit(t *testing.T) {
	cfg := testConfig(t)
	cfg.Runtime.HoldUnknownMailSamples = true
	cfg.Mailbox.MarkSeen = false

	qcReportMail := &Mail{
		UID:        "2806",
		UIDValidity: 1,
		Subject:    "定量定性库检报告-广州云准医药-8个文库",
		Sender:     "诺禾运营",
		SenderAddr: "pm@novogene.com",
		Date:       "2026-12-10T09:00:00Z",
		BodyText:   "您好，附件为本次送样定量定性库检报告，请查收确认。",
	}
	unknownDeliveryMail := &Mail{
		UID:        "2808",
		UIDValidity: 1,
		Subject:    "【诺禾致源数据完成交付提醒】-X101SC26111310",
		Sender:     "诺禾交付",
		SenderAddr: "deliver@novogene.com",
		Date:       "2026-12-11T04:00:00Z",
		BodyText:   "样品个数：14\n样品名称：AM5CK472,AM5CK473,AM5CK474等\n交付数据路径：oss://novogene-data/X101SC26111310\n交付文件总大小：188.5G",
	}

	// 1. Verify -mark-baseline records both filtered & historical delivery baseline with 0 tasks queued.
	baseCfg := *cfg
	baseCfg.Runtime.StateFile = filepath.Join(t.TempDir(), "baseline-tasks.json")
	mbBase := &fakeMailbox{mails: []*Mail{qcReportMail, unknownDeliveryMail}}
	if err := runBaselineScan(context.Background(), &baseCfg, []mailAccount{{baseCfg.Mailbox, mbBase}}, nil); err != nil {
		t.Fatalf("runBaselineScan err: %v", err)
	}
	stBase, err := LoadState(baseCfg.Runtime.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	if len(stBase.Tasks) != 0 || len(stBase.Messages) != 2 {
		t.Fatalf("expected 0 tasks and 2 baseline messages, got tasks=%d msgs=%d", len(stBase.Tasks), len(stBase.Messages))
	}
	var decisions []string
	for _, rec := range stBase.Messages {
		decisions = append(decisions, rec.Decision+":"+rec.FilterReason)
	}
	joined := strings.Join(decisions, " | ")
	if !strings.Contains(joined, "filtered:非数据交付邮件：文库定量/定性库检报告") || !strings.Contains(joined, "baseline:历史基线跳过") || !strings.Contains(joined, "AM5CK472") {
		t.Fatalf("unexpected baseline audit reasons: %s", joined)
	}

	// 2. Verify live polling holds unknown sample prefix AM5CK472 in taskBlocked without connecting SSH!
	mbLive := &fakeMailbox{mails: []*Mail{qcReportMail, unknownDeliveryMail}}
	noSSH := func() (Remote, error) {
		t.Fatal("held unknown-prefix mail must NOT connect SSH or start download")
		return nil, nil
	}
	err = runPipeline(context.Background(), cfg, mbLive, noSSH, false)
	if err == nil || !strings.Contains(err.Error(), "AM5CK472") {
		t.Fatalf("expected held task warning mentioning AM5CK472, got %v", err)
	}
	stLive, err := LoadState(cfg.Runtime.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	if len(stLive.Tasks) != 1 {
		t.Fatalf("expected 1 held task, got %d", len(stLive.Tasks))
	}
	for _, task := range stLive.Tasks {
		if task.Status != taskBlocked || len(task.UnknownSamples) == 0 || task.UnknownSamples[0] != "AM5CK472" {
			t.Fatalf("unexpected held task: %+v", task)
		}
		// Mark ManualIgnored -> subsequent poll skips cleanly with zero error!
		task.ManualIgnored = true
	}
	if err := stLive.Save(cfg.Runtime.StateFile); err != nil {
		t.Fatal(err)
	}
	if err := runPipeline(context.Background(), cfg, mbLive, noSSH, false); err != nil {
		t.Fatalf("manual_ignored task should be skipped without error, got %v", err)
	}
}

func TestCompletionEmailNotificationAndSizeFallback(t *testing.T) {
	t.Setenv("TEST_FEISHU_PASS", "dummy-smtp-secret")
	taskID := digest("xingyuan-done-batch")
	dlState := newState()
	dlState.Tasks[taskID] = &Task{
		ID:            taskID,
		Vendor:        "xingyuan",
		Address:       "obs://demo-seq-bucket/RPcsn261103/RPcsn261103",
		SourceMailKey: "mail:1508",
		SourceSubject: "【数据交付】星源4例样本",
		Status:        taskDone,
	}
	aState := newAnalysisState()
	aState.Groups["5GEMX-486"] = &SampleGroupRecord{
		GroupKey:      "5GEMX-486",
		DisplayID:     "AM5CFX486",
		SourceTaskIDs: []string{taskID},
		Metadata:      &SampleMetadata{Species: "Mus_musculus"},
		Status:        analysisDone,
		Pipeline:      pipelineCellRangerCountV9,
		TargetNode:    "node01",
		SGEJobID:      "62679",
		ArchiveDir:    "/share/home/guests04/auto_deliver/results/AM5CFX486",
		Deliverables:  map[string]string{"web_summary": "/share/home/guests04/auto_deliver/results/AM5CFX486/outs/web_summary.html"},
		Metrics: map[string]string{
			"Estimated Number of Cells":                 "9,459",
			"Mean Reads per Cell":                       "68,144",
			"Median Genes per Cell":                     "1,981",
			"Valid Barcodes":                            "97.6%",
			"Reads Mapped Confidently to Transcriptome": "70.0%",
		},
	}

	remote := &fakeSGERemote{
		files: map[string]string{
			"/share/home/guests04/auto_deliver/results/AM5CFX486/outs/web_summary.html": "<html><body>10x QC</body></html>",
		},
	}
	cfg := &Config{
		Notify: &NotifyCfg{
			Enabled:          true,
			SMTPHost:         "smtp.feishu.cn",
			SMTPPort:         465,
			SSL:              true,
			From:             "bot@example.com",
			FromName:         "云准生信交付自动化平台",
			PasswordEnv:      "TEST_FEISHU_PASS",
			Recipients:       []string{"lab-lead@company.example.com", "hpc-admin@company.example.com"},
			SubjectPrefix:    "【生信自动交付完成】",
			MonitorURL:       "https://monitor.example.com/yunzhun-oss-monitor/",
			AttachWebSummary: true,
			MaxAttachMB:      25,
		},
	}

	var sentPayloads [][]byte
	origSender := defaultSMTPSender
	defer func() { defaultSMTPSender = origSender }()
	// First attempt simulates SMTP 552 size rejection when attachment is present; second succeeds!
	defaultSMTPSender = func(_ context.Context, _ *NotifyCfg, _ string, _ []string, msg []byte) error {
		sentPayloads = append(sentPayloads, msg)
		if len(sentPayloads) == 1 {
			return errors.New("552 5.3.4 message size exceeds fixed maximum message size")
		}
		return nil
	}

	sent, err := SendCompletionNotifications(context.Background(), remote, cfg, dlState, aState, "")
	if err != nil || sent != 1 {
		t.Fatalf("expected 1 notification after size fallback, got sent=%d err=%v", sent, err)
	}
	if len(sentPayloads) != 2 {
		t.Fatalf("expected 2 SMTP calls (with attachment -> fallback without attachment), got %d", len(sentPayloads))
	}
	if !strings.Contains(string(sentPayloads[0]), "AM5CFX486_web_summary.html") {
		t.Fatal("first payload should contain web_summary.html attachment")
	}
	if strings.Contains(string(sentPayloads[1]), "Content-Disposition: attachment") {
		t.Fatal("fallback payload must omit binary attachment")
	}
	if dlState.Tasks[taskID].NotifiedAt == "" {
		t.Fatal("NotifiedAt was not stamped")
	}

	// Idempotency: second call without forceTarget sends 0 emails.
	sent2, err := SendCompletionNotifications(context.Background(), remote, cfg, dlState, aState, "")
	if err != nil || sent2 != 0 {
		t.Fatalf("expected idempotent 0 resend, got sent=%d err=%v", sent2, err)
	}
}

func TestShimoExpectedRolesConflictAndPauseDispatch(t *testing.T) {
	tsv := strings.Join([]string{
		"测序标号\t物种\t建库类型\t客户",
		"FX500\t人\tGEM-X+TB\t示例业务员A",
		"FX501\t小鼠\tGEM-X+T\t李强",
		"HX999\t人\tGEM-X\t冲突测试A",
		"HX999\t小鼠\tGEM-X\t冲突测试B",
	}, "\n") + "\n"
	p, err := ParseShimoTableBytes("shimo.tsv", []byte(tsv))
	if err != nil {
		t.Fatalf("ParseShimoTableBytes: %v", err)
	}

	// 1. FX500 (GEM-X+TB) must infer gex+tcr+bcr so early-arriving AM5CFX500 waits for paired TCR/BCR.
	m500, ok, err := p.Lookup(context.Background(), "AM5CFX500", "CFX500")
	if err != nil || !ok {
		t.Fatalf("Lookup AM5CFX500 failed: ok=%v err=%v", ok, err)
	}
	if m500.Species != "Homo_sapiens" {
		t.Fatalf("expected Homo_sapiens, got %q", m500.Species)
	}
	if strings.Join(m500.ExpectedRoles, ",") != "bcr,gex,tcr" {
		t.Fatalf("expected bcr,gex,tcr for GEM-X+TB, got %v", m500.ExpectedRoles)
	}

	state := newAnalysisState()
	if _, err := state.IngestManifest(RenameManifest{
		TaskID:      "t500",
		DeliveryDir: "/share/home/guests04/raw/novogene/b500",
		Entries: []RenameEntry{
			{SampleID: "AM5CFX500", Read: "R1", StandardRelPath: "standardized/AM5CFX500_S1_L001_R1_001.fastq.gz"},
			{SampleID: "AM5CFX500", Read: "R2", StandardRelPath: "standardized/AM5CFX500_S1_L001_R2_001.fastq.gz"},
		},
	}, "/share/raw/m500.json"); err != nil {
		t.Fatal(err)
	}
	g500 := state.Groups["5GEMX-500"]
	g500.Metadata = &m500
	g500.RecomputeReadiness()
	if g500.Status != analysisWaitingLibs || strings.Join(g500.MissingRoles, ",") != "bcr,tcr" {
		t.Fatalf("expected early GEX for GEM-X+TB to stay waiting_libraries [bcr,tcr], got status=%s missing=%v", g500.Status, g500.MissingRoles)
	}

	// 2. FX501 (GEM-X+T) must infer gex+tcr.
	m501, ok, _ := p.Lookup(context.Background(), "AM5CFX501", "CFX501")
	if !ok || strings.Join(m501.ExpectedRoles, ",") != "gex,tcr" {
		t.Fatalf("expected gex,tcr for GEM-X+T, got ok=%v roles=%v", ok, m501.ExpectedRoles)
	}

	// 3. HX999 with conflicting Human vs Mouse rows must fail closed (empty Species).
	m999, ok, _ := p.Lookup(context.Background(), "AM3HX999", "HX999")
	if !ok || m999.Species != "" {
		t.Fatalf("expected conflicting Shimo rows to fail closed with empty species, got ok=%v species=%q", ok, m999.Species)
	}

	// 4. PauseDispatch blocks SGE qsub selection immediately.
	node, reason := EvaluateGuardrails(&AnalysisCfg{
		PauseDispatch:     true,
		AllowedNodes:      []string{"node01"},
		MaxConcurrentJobs: 2,
		MaxNodeLoad:       40,
	}, &ClusterSnapshot{
		Nodes: map[string]*NodeHealth{"node01": {Hostname: "node01", Load: 1.0, LoadValid: true, MemAvailGB: 500}},
	}, time.Now(), true)
	if node != "" || !strings.Contains(reason, "pause_dispatch") {
		t.Fatalf("expected PauseDispatch to block dispatch, got node=%q reason=%q", node, reason)
	}

	// 5. Explicit Sample column flags unrecognized digit-leading IDs as unknown samples, while DateFlex (20261207-F1) is recognized as 10X Flex.
	_, known, unknowns := extractSamplesAndGBFromRows([][]string{
		{"Sample", "Raw_Base(G)"},
		{"20261207-F1", "260.1"},
		{"20261207-XYZ9", "262.2"},
	})
	if len(known) != 1 || known[0].LibraryRole != "flex" || strings.Join(unknowns, ",") != "20261207-XYZ9" {
		t.Fatalf("expected 20261207-F1 as flex and 20261207-XYZ9 as unknown, got known=%+v unknowns=%v", known, unknowns)
	}
}

func TestFlexMultiplexSanitizationShimoDetailAndPlan(t *testing.T) {
	if got := SanitizeFlexSubSampleID("①NO-S+sham"); got != "1_NO-S_sham" {
		t.Fatalf("SanitizeFlexSubSampleID(①NO-S+sham) = %q, want 1_NO-S_sham", got)
	}
	if got := SanitizeFlexSubSampleID("1NO-S+sham"); got != "1NO-S_sham" {
		t.Fatalf("SanitizeFlexSubSampleID(1NO-S+sham) = %q, want 1NO-S_sham", got)
	}
	if got := SanitizeFlexSubSampleID("⑥SAR+dMCAO-d14"); got != "6_SAR_dMCAO-d14" {
		t.Fatalf("SanitizeFlexSubSampleID(⑥SAR+dMCAO-d14) = %q, want 6_SAR_dMCAO-d14", got)
	}
	if bc, err := NormalizeFlexProbeBarcodeIDs("小鼠BC002"); err != nil || bc != "BC002" {
		t.Fatalf("NormalizeFlexProbeBarcodeIDs(小鼠BC002) = %q, err=%v", bc, err)
	}
	// Duplicate barcode across sub-samples must fail closed.
	if _, err := NormalizeAndValidateFlexSamples([]FlexSubSample{
		{OriginalName: "CC", ProbeBarcodeIDs: "小鼠BC002"},
		{OriginalName: "CV", ProbeBarcodeIDs: "小鼠BC002"},
	}); err == nil {
		t.Fatal("expected duplicate BC002 across sub-samples to fail closed")
	}

	// Step 1: Flex library without 《Flex样品子样品名称及探针》 rows must stay blocked.
	st := newAnalysisState()
	_, err := st.IngestManifest(RenameManifest{
		TaskID:      "tflex1",
		DeliveryDir: "/share/home/guests04/auto_deliver/raw/xingyuan/d1",
		Entries: []RenameEntry{
			{SampleID: "20261207-F1", Read: "R1", StandardRelPath: "standardized/20261207-F1/20261207-F1_S1_L999_R1_001.fastq.gz"},
			{SampleID: "20261207-F1", Read: "R2", StandardRelPath: "standardized/20261207-F1/20261207-F1_S1_L999_R2_001.fastq.gz"},
		},
	}, "/share/d1/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	g := st.Groups["FLEX-20261207-F1"]
	if g == nil {
		t.Fatal("missing group FLEX-20261207-F1")
	}
	g.Metadata = &SampleMetadata{SampleID: "20261207-F1", Species: "Mus_musculus", KitType: "Flex文库"}
	g.RecomputeReadiness()
	if g.Status != analysisBlocked || !strings.Contains(g.BlockedReason, "Flex样品子样品名称及探针") {
		t.Fatalf("expected Flex without sub-samples to stay blocked waiting for Flex样品子样品名称及探针, got status=%s reason=%q", g.Status, g.BlockedReason)
	}

	// Step 2: Parse concatenated Shimo 外部文库送测记录 + Flex样品子样品名称及探针 TSV (matching Lin老师's exact sheet headers: 文库名称 | 子样品名称 | 探针编号).
	shimoTSV := strings.Join([]string{
		"样本编号\t物种名称\t建库类型\t客户姓名",
		"20261207-F1\t小鼠\tFlex文库\t示例课题组B",
		"文库名称\t子样品名称\t探针编号",
		"20261207-F1\t①NO-S+sham\t小鼠BC002",
		"20261207-F1\t②SAR+sham\t小鼠BC006",
		"20261207-F1\t③NO-S+dMCAO-d3\t小鼠BC008",
		"20261207-F1\t④SAR+dMCAO-d3\t小鼠BC009",
		"20261207-F1\t⑤NO-S+dMCAO-d14\t小鼠BC010",
		"20261207-F1\t⑥SAR+dMCAO-d14\t小鼠BC011",
	}, "\n") + "\n"
	shimoP, err := ParseShimoTableBytes("shimo.tsv", []byte(shimoTSV))
	if err != nil {
		t.Fatal(err)
	}
	meta, ok, err := shimoP.Lookup(context.Background(), "20261207-F1", "20261207-F1")
	if err != nil || !ok || len(meta.FlexSamples) != 6 || meta.PipelineOverride != pipelineCellRangerFlexV9 {
		t.Fatalf("unexpected Flex lookup: ok=%v err=%v meta=%+v", ok, err, meta)
	}
	g.Metadata = &meta
	g.RecomputeReadiness()
	if g.Status != analysisReady {
		t.Fatalf("expected Flex group with 6 sub-samples to unblock to ready, got status=%s reason=%q", g.Status, g.BlockedReason)
	}

	// Regression check: legacy groups ingested under CUSTOM-20261207-F1 with "gex" library role must also reach ready without spurious missing "flex" role.
	legacyFlex := &SampleGroupRecord{
		GroupKey:       "CUSTOM-20261207-F1",
		DisplayID:      "20261207-F1",
		Platform:       "10x",
		HasUnknownCode: true,
		Status:         analysisBlocked,
		Libraries: map[string]*LibraryDelivery{
			"gex": {SampleID: "20261207-F1", Role: "gex", FastqDirs: []string{"/share/home/guests04/auto_deliver/raw/xingyuan/d1/standardized/20261207-F1"}},
		},
		Metadata: &meta,
	}
	legacyFlex.RecomputeReadiness()
	if legacyFlex.Status != analysisReady || len(legacyFlex.MissingRoles) != 0 {
		t.Fatalf("expected legacy gex-keyed Flex group to reach ready, got status=%s missing=%v reason=%q", legacyFlex.Status, legacyFlex.MissingRoles, legacyFlex.BlockedReason)
	}

	// Step 3: BuildPipelinePlan generates 10x Cell Ranger 9.0.1 compliant pure-ASCII multi_config.csv with 2020-A v1.0.1 probe-set.
	acfg := &AnalysisCfg{
		AllowedNodes:  []string{"node01"},
		NodeWorkRoots: map[string]string{"node01": "/share1/guests04/work"},
		ArchiveRoot:   "/share/home/guests04/auto_deliver/results",
		LocalCores:    12,
		LocalMemGB:    96,
	}
	plan, err := BuildPipelinePlan(g, acfg, "node01", "20261207-F1_run1")
	if err != nil {
		t.Fatalf("BuildPipelinePlan Flex: %v", err)
	}
	csv := plan.AuxFiles["multi_config.csv"]
	for _, want := range []string{
		"probe-set,/share/apps/10x/cellranger-9.0.1/probe_sets/Chromium_Mouse_Transcriptome_Probe_Set_v1.0.1_mm10-2020-A.csv",
		"create-bam,true",
		"[samples]\nsample_id,probe_barcode_ids\n",
		"1_NO-S_sham,BC002\n",
		"6_SAR_dMCAO-d14,BC011\n",
	} {
		if !strings.Contains(csv, want) {
			t.Fatalf("Flex multi_config.csv missing %q:\n%s", want, csv)
		}
	}
	if strings.Contains(csv, "①") || strings.Contains(csv, "+") {
		t.Fatalf("Flex multi_config.csv leaked illegal non-ASCII or '+' characters:\n%s", csv)
	}
}

func TestPerNodeConcurrencySpreadingAndProteinRoles(t *testing.T) {
	// 1. Nil *SSH.Close() must not panic when SSH dial fails while tunnel is down.
	var nilSSH *SSH
	nilSSH.Close()

	// 2. Shimo 5' kit notations with "+蛋白" and "+标签" must include "protein" in ExpectedRoles.
	if got := strings.Join(inferExpectedRolesFromShimoKitType("GEM-X 5'+B+蛋白"), ","); got != "bcr,gex,protein" {
		t.Fatalf("GEM-X 5'+B+蛋白 expected bcr,gex,protein, got %q", got)
	}
	if got := strings.Join(inferExpectedRolesFromShimoKitType("GEMX 5'+标签"), ","); got != "gex,protein" {
		t.Fatalf("GEMX 5'+标签 expected gex,protein, got %q", got)
	}

	// 3. With MaxConcurrentJobs=4 and MaxPerNodeJobs=2, 4 consecutive submissions in one tick spread 2+2 across node01 and node02.
	cfg := &AnalysisCfg{
		AllowedNodes:      []string{"node01", "node02"},
		MaxConcurrentJobs: 4,
		MaxPerNodeJobs:    2,
		MaxNodeLoad:       45.0,
		MinNodeAvailMemGB: 160,
		LocalCores:        12,
		LocalMemGB:        96,
		MinWorkFreeGB:     500,
	}
	snap := &ClusterSnapshot{
		ActiveUserJobs:       0,
		ActiveUserJobsByNode: map[string]int{},
		WorkFreeGB:           map[string]int64{"node01": 2000, "node02": 1700},
		Nodes: map[string]*NodeHealth{
			"node01": {Hostname: "node01", Load: 0.03, LoadValid: true, MemAvailGB: 820},
			"node02": {Hostname: "node02", Load: 0.14, LoadValid: true, MemAvailGB: 810},
		},
	}
	var picked []string
	for i := 0; i < 5; i++ {
		node, reason := EvaluateGuardrails(cfg, snap, time.Now(), true)
		if node == "" {
			if i != 4 || !strings.Contains(reason, "max_concurrent_jobs=4") {
				t.Fatalf("step %d unexpected block: %s", i, reason)
			}
			break
		}
		picked = append(picked, node)
		reserveSubmittedNodeCapacity(snap, node, cfg.LocalCores, cfg.LocalMemGB)
	}
	if len(picked) != 4 || snap.ActiveUserJobsByNode["node01"] != 2 || snap.ActiveUserJobsByNode["node02"] != 2 {
		t.Fatalf("expected 2+2 even spread across node01 and node02, got picked=%v byNode=%v", picked, snap.ActiveUserJobsByNode)
	}
}

func TestSelfGeneratedNotificationAndHuadaOutsDeliverables(t *testing.T) {
	// 1. Self-generated completion notification mail quoting obs:// URI must be filtered out, not ingested as a redelivery.
	c := testConfig(t)
	c.Runtime.AllowRedeliveryOnNewMail = true
	c.Notify = &NotifyCfg{
		Enabled:       true,
		From:          "notify-bot@example.com",
		SubjectPrefix: "【生信自动交付完成】",
	}
	st := &State{
		Version:  1,
		Scope:    executionScope(c),
		Messages: map[string]*MessageState{},
		Tasks:    map[string]*Task{},
	}
	echoMail := &Mail{
		UID:          "2862",
		UIDValidity:  1,
		Subject:      "【生信自动交付完成】 星源生物 (华为云 OBS) - SAMPLE-F1、SAMPLE-F2（共 2 例样本）",
		SenderAddr:   "notify-bot@example.com",
		SenderDomain: "example.com",
		BodyText:     "数据源地址：obs://vendor-bucket/BATCH-001",
	}
	if err := recordDelivery(c, c.Mailbox, st, echoMail); err != nil {
		t.Fatalf("recordDelivery on self notification failed: %v", err)
	}
	if len(st.Tasks) != 0 {
		t.Fatalf("expected 0 tasks created from self-echo completion mail, got %d", len(st.Tasks))
	}
	msgRec := st.Messages[messageKey(mailboxScope(c.Mailbox, 1), "2862")]
	if msgRec == nil || !msgRec.Ignored || msgRec.Decision != "filtered" || !strings.Contains(msgRec.FilterReason, "系统自身发送") {
		t.Fatalf("expected self-echo mail marked filtered, got %+v", msgRec)
	}

	// 2. Huada dnbc4tools3.0 uses outs/ + <ID>_scRNA_report.html + metrics_summary.xls and renders Huada metric columns in completion mail.
	aCfg := &AnalysisCfg{
		Enabled:       true,
		ArchiveRoot:   "/share/home/guests04/results",
		NodeWorkRoots: map[string]string{"node01": "/share1/node-01/guests04/work"},
	}
	gHuada := &SampleGroupRecord{
		GroupKey:   "HUADA-1087",
		DisplayID:  "CMGI1087",
		Platform:   "huada",
		Pipeline:   pipelineDNBC4ToolsRNA,
		TargetNode: "node01",
		SGEJobID:   "272",
		ArchiveDir: "/share/home/guests04/results/CMGI1087",
		Libraries: map[string]*LibraryDelivery{
			"huada_cdna":  {SampleID: "CMGI1087", Role: "huada_cdna", FastqDirs: []string{"/share/raw/CMGI1087"}, R1Files: []string{"/share/raw/CMGI1087/R1.fq.gz"}, R2Files: []string{"/share/raw/CMGI1087/R2.fq.gz"}},
			"huada_oligo": {SampleID: "OMGI1087", Role: "huada_oligo", FastqDirs: []string{"/share/raw/OMGI1087"}, R1Files: []string{"/share/raw/OMGI1087/R1.fq.gz"}, R2Files: []string{"/share/raw/OMGI1087/R2.fq.gz"}},
		},
		Metadata: &SampleMetadata{Species: "Homo_sapiens"},
		Metrics: map[string]string{
			"Estimated number of cell":                  "13,304",
			"Mean reads per cell":                       "29,597",
			"Median genes per cell":                     "1,528",
			"cDNA Valid barcodes":                       "92.68%",
			"Reads mapped to genome":                    "95.36%",
			"Reads mapped confidently to transcriptome": "80.51%",
		},
	}
	gMulti := &SampleGroupRecord{
		GroupKey:   "5GEMX-490",
		DisplayID:  "AM5CFX490",
		Platform:   "10x",
		Pipeline:   pipelineCellRangerMultiV9,
		TargetNode: "node01",
		SGEJobID:   "201",
		ArchiveDir: "/share/home/guests04/results/AM5CFX490",
		Metadata:   &SampleMetadata{Species: "Homo_sapiens"},
		Metrics: map[string]string{
			"Cells":               "17,668",
			"Mean reads per cell": "14,653",
			"Median genes per cell": "1,529",
			"Valid barcodes":      "90.4%",
			"Mapped to genome":    "91.4%",
		},
	}
	planH, err := BuildPipelinePlan(gHuada, aCfg, "node01", "CMGI1087_run1")
	if err != nil {
		t.Fatal(err)
	}
	if planH.OutputSubdir != "outs" || planH.MetricsCSVRelPath != "outs/metrics_summary.xls" {
		t.Fatalf("expected Huada outs + metrics_summary.xls, got subdir=%q metrics=%q", planH.OutputSubdir, planH.MetricsCSVRelPath)
	}
	scriptH, err := RenderWrapperScript(planH)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(scriptH, "CMGI1087_scRNA_report.html") || !strings.Contains(scriptH, `endswith((".xls", ".tsv"))`) {
		t.Fatalf("expected Huada report check and TSV delimiter support in wrapper script")
	}
	_, plainBody, htmlBody := RenderCompletionEmailContent(c.Notify, NotificationBatch{
		BatchKey: "mail:2857",
		Tasks:    []*Task{{ID: "t1", Vendor: "haplox", Address: "rayfile://host/dir"}},
		Groups:   []*SampleGroupRecord{gHuada, gMulti},
	}, false, "")
	if strings.Contains(htmlBody, "转录组比对率") || !strings.Contains(htmlBody, "基因组比对率") {
		t.Fatalf("expected completion email column header switched to 基因组比对率")
	}
	for _, want := range []string{"13,304", "29,597", "1,528", "95.36%", "17,668", "14,653", "1,529", "91.4%"} {
		if !strings.Contains(plainBody, want) || !strings.Contains(htmlBody, want) {
			t.Fatalf("expected metric %q in completion email, plain=%s", want, plainBody)
		}
	}
	if !strings.Contains(htmlBody, "92.68%") {
		t.Fatalf("expected Huada cDNA Valid barcodes 92.68%% in HTML email")
	}

	// 3. Reversed Xingyuan MD5 header ("filename\tmd5value") is stripped by writeAutoMultiDirMD5Script,
	// and CleanupFailedIncoming emits stale-attempt garbage collection upon success.
	var md5Job strings.Builder
	writeAutoMultiDirMD5Script(&md5Job, VendorServerCfg{MD5File: "md5.txt", CleanupFailedIncoming: true}, "55c76515e08c71ead8635e68ccddce2a", "/data/dest", false, "")
	if !strings.Contains(md5Job.String(), `(file(name)?|path)[[:space:]]+md5(value|sum)?`) {
		t.Fatalf("expected reversed filename/md5value header regex in auto MD5 script")
	}
	if !strings.Contains(md5Job.String(), `old_inc in "$root/.yunzhun/"`) || !strings.Contains(md5Job.String(), `old_att in "$root/deliveries/"`) {
		t.Fatalf("expected stale failed-attempt directory sweep in auto MD5 script")
	}
}

func TestHuadaRatSupportedAnd10xRatFailsClosed(t *testing.T) {
	huadaRatRef, err := ResolveReference("大鼠", "huada_rna", nil)
	if err != nil || huadaRatRef != "/share/database/genome/Rattus_norvegicus/transcriptome/huada" {
		t.Fatalf("expected Huada Rat reference, got %q err=%v", huadaRatRef, err)
	}
	if _, err := ResolveReference("大鼠", "gex", nil); err == nil || !strings.Contains(err.Error(), "Rn6") {
		t.Fatalf("expected 10x Rat to fail closed with Rn6/mRatBN7.2 note, got err=%v", err)
	}

	aCfg := &AnalysisCfg{
		Enabled:       true,
		ArchiveRoot:   "/share/home/guests04/results",
		NodeWorkRoots: map[string]string{"node01": "/share1/node-01/guests04/work"},
	}
	gHuadaRat := &SampleGroupRecord{
		GroupKey:  "HUADA-1089",
		DisplayID: "CMGI1089",
		Platform:  "huada",
		Libraries: map[string]*LibraryDelivery{
			"huada_cdna":  {SampleID: "CMGI1089", Role: "huada_cdna", FastqDirs: []string{"/share/raw/CMGI1089"}, R1Files: []string{"/share/raw/CMGI1089/R1.fq.gz"}, R2Files: []string{"/share/raw/CMGI1089/R2.fq.gz"}},
			"huada_oligo": {SampleID: "OMGI1089", Role: "huada_oligo", FastqDirs: []string{"/share/raw/OMGI1089"}, R1Files: []string{"/share/raw/OMGI1089/R1.fq.gz"}, R2Files: []string{"/share/raw/OMGI1089/R2.fq.gz"}},
		},
		Metadata: &SampleMetadata{Species: "大鼠"},
	}
	planRat, err := BuildPipelinePlan(gHuadaRat, aCfg, "node01", "CMGI1089_run1")
	if err != nil {
		t.Fatalf("BuildPipelinePlan for Huada Rat failed: %v", err)
	}
	cmdStr := strings.Join(planRat.CommandArgs, " ")
	if !strings.Contains(cmdStr, "/share/database/genome/Rattus_norvegicus/transcriptome/huada") {
		t.Fatalf("expected Huada Rat genomeDir in command, got: %s", cmdStr)
	}

	g10xRat := &SampleGroupRecord{
		GroupKey:  "3GEMX-999",
		DisplayID: "AM3HX999",
		Platform:  "10x",
		IsGEMX:    true,
		Libraries: map[string]*LibraryDelivery{
			"gex": {SampleID: "AM3HX999", Role: "gex", FastqDirs: []string{"/share/raw/AM3HX999"}},
		},
		Metadata: &SampleMetadata{Species: "大鼠"},
	}
	if _, err := BuildPipelinePlan(g10xRat, aCfg, "node01", "AM3HX999_run1"); err == nil {
		t.Fatal("expected 10x Rat BuildPipelinePlan to fail closed")
	}

	// Zebrafish (Danio_rerio): 10x GEX routes to GRCz11.115 while Huada fails closed.
	g10xZebrafish := &SampleGroupRecord{
		GroupKey:  "3GEMX-652",
		DisplayID: "AM3HX652",
		Platform:  "10x",
		IsGEMX:    true,
		Libraries: map[string]*LibraryDelivery{
			"gex": {SampleID: "AM3HX652", Role: "gex", FastqDirs: []string{"/share/raw/AM3HX652"}},
		},
		Metadata: &SampleMetadata{Species: "斑马鱼"},
	}
	planZf, err := BuildPipelinePlan(g10xZebrafish, aCfg, "node01", "AM3HX652_run1")
	if err != nil {
		t.Fatalf("BuildPipelinePlan for 10x Zebrafish failed: %v", err)
	}
	if !strings.Contains(strings.Join(planZf.CommandArgs, " "), "/share/database/genome/Danio_rerio/transcriptome/GRCz11.115") {
		t.Fatalf("expected GRCz11.115 transcriptome in 10x Zebrafish command, got: %v", planZf.CommandArgs)
	}
	gHuadaZf := &SampleGroupRecord{
		GroupKey:  "HUADA-9999",
		DisplayID: "CMGI9999",
		Platform:  "huada",
		Libraries: map[string]*LibraryDelivery{
			"huada_cdna":  {SampleID: "CMGI9999", Role: "huada_cdna", FastqDirs: []string{"/share/raw/CMGI9999"}, R1Files: []string{"/share/raw/CMGI9999/R1.fq.gz"}, R2Files: []string{"/share/raw/CMGI9999/R2.fq.gz"}},
			"huada_oligo": {SampleID: "OMGI9999", Role: "huada_oligo", FastqDirs: []string{"/share/raw/OMGI9999"}, R1Files: []string{"/share/raw/OMGI9999/R1.fq.gz"}, R2Files: []string{"/share/raw/OMGI9999/R2.fq.gz"}},
		},
		Metadata: &SampleMetadata{Species: "斑马鱼"},
	}
	if _, err := BuildPipelinePlan(gHuadaZf, aCfg, "node01", "CMGI9999_run1"); err == nil {
		t.Fatal("expected Huada Zebrafish BuildPipelinePlan to fail closed")
	}
}

func TestShimoFeatureRefSheetAndDynamicFeatureRefCSV(t *testing.T) {
	// 1. Trademark ™ & spaces must strip cleanly to pure ASCII for Cell Ranger MULTI_PREFLIGHT.
	if got := SanitizeFeatureRefID("TotalSeq™-B0301 anti-mouse Hashtag 1"); got != "TotalSeq-B0301_anti-mouse_Hashtag_1" {
		t.Fatalf("SanitizeFeatureRefID got %q", got)
	}
	// 2. Parse Shimo 3端 + 抗体标签或蛋白信息 rows matching Lin老师's exact screenshot (HX693 + TotalSeq™-B0301..0303).
	tsv := strings.Join([]string{
		"测序标号\t物种名称\t建库类型\t预期文库\t客户单位\t样品名称\t来源工作表\tFlex子样本\t蛋白标签明细",
		"HX693\t小鼠\tv4+标签\tgex,protein\t省医\tm1\t3端!D5001\t\tTotalSeq™-B0301 anti-mouse Hashtag 1:ACCCACCAGTAAGAC;TotalSeq™-B0302 anti-mouse Hashtag 2:GGTCGAGAGCATTCA;TotalSeq™-B0303 anti-mouse Hashtag 3:CTTGCCGCATGTCAT",
		"测序标号\t抗体/标签名称\tBarcode序列\tpattern（选填）\t物种",
		"FX497\tCD27_TotalSeqA\tCAAGGTATGTCACTG\t\t人",
		"FX497\tCD28_Custom\tATTAAGAGCGTGTTG\t5PNNNNNNNNNN(BC)NNNNNNNNN\t人",
	}, "\n") + "\n"
	prov, err := ParseShimoTableBytes("shimo.tsv", []byte(tsv))
	if err != nil {
		t.Fatalf("ParseShimoTableBytes: %v", err)
	}

	// Lookup via vendor IDs AM3HX693 / AM3PHX693 -> base HX693
	meta693, ok, err := prov.Lookup(context.Background(), "AM3HX693", "HX693")
	if err != nil || !ok || len(meta693.FeatureRefs) != 3 {
		t.Fatalf("expected 3 FeatureRefs for AM3HX693, ok=%v err=%v meta=%+v", ok, err, meta693)
	}

	// Verify blocked group auto-unblocks once FeatureRefs arrive in metadata, while manual_ignored stays ignored!
	g := &SampleGroupRecord{
		GroupKey:  "3GEMX-693",
		DisplayID: "AM3HX693",
		Platform:  "10x",
		IsGEMX:    true,
		Status:    analysisBlocked,
		Libraries: map[string]*LibraryDelivery{
			"gex":     {SampleID: "AM3HX693", OANormalizedID: "HX693", Role: "gex", FastqDirs: []string{"/share/raw/AM3HX693"}},
			"protein": {SampleID: "AM3PHX693", OANormalizedID: "PHX693", Role: "protein", FastqDirs: []string{"/share/raw/AM3PHX693"}},
		},
		Metadata: &SampleMetadata{Species: "小鼠", ExpectedRoles: []string{"gex", "protein"}},
	}
	g.RecomputeReadiness()
	if g.Status != analysisBlocked || !strings.Contains(g.BlockedReason, "抗体标签或蛋白信息") {
		t.Fatalf("expected missing feature_refs to block waiting for 抗体标签或蛋白信息, got status=%s reason=%q", g.Status, g.BlockedReason)
	}
	g.Metadata = &meta693
	g.RecomputeReadiness()
	if g.Status != analysisReady {
		t.Fatalf("expected group to auto-unblock to ready once FeatureRefs arrive, got status=%s reason=%q", g.Status, g.BlockedReason)
	}

	aCfg := &AnalysisCfg{
		Enabled:       true,
		ArchiveRoot:   "/share/home/guests04/auto_deliver/results",
		NodeWorkRoots: map[string]string{"node01": "/share1/guests04/work"},
	}
	plan, err := BuildPipelinePlan(g, aCfg, "node01", "AM3HX693_run1")
	if err != nil {
		t.Fatalf("BuildPipelinePlan: %v", err)
	}
	frefCSV := plan.AuxFiles["feature_ref.csv"]
	for _, want := range []string{
		"id,name,read,pattern,sequence,feature_type\n",
		"TotalSeq-B0301_anti-mouse_Hashtag_1,TotalSeq-B0301_anti-mouse_Hashtag_1,R2,5PNNNNNNNNNN(BC),ACCCACCAGTAAGAC,Antibody Capture\n",
		"TotalSeq-B0303_anti-mouse_Hashtag_3,TotalSeq-B0303_anti-mouse_Hashtag_3,R2,5PNNNNNNNNNN(BC),CTTGCCGCATGTCAT,Antibody Capture\n",
	} {
		if !strings.Contains(frefCSV, want) {
			t.Fatalf("feature_ref.csv missing %q:\n%s", want, frefCSV)
		}
	}
	if !strings.Contains(plan.AuxFiles["multi_config.csv"], "reference,/share1/guests04/work/AM3HX693_run1/feature_ref.csv\n") {
		t.Fatalf("multi_config.csv did not reference generated feature_ref.csv:\n%s", plan.AuxFiles["multi_config.csv"])
	}

	// Verify TotalSeqA auto-infers 5P(BC) and explicit pattern is preserved on FX497
	meta497, ok, err := prov.Lookup(context.Background(), "AM5PFX497", "PFX497")
	if err != nil || !ok || len(meta497.FeatureRefs) != 2 {
		t.Fatalf("expected 2 FeatureRefs for FX497, got ok=%v err=%v meta=%+v", ok, err, meta497)
	}
	if meta497.FeatureRefs[0].Pattern != "5P(BC)" || meta497.FeatureRefs[1].Pattern != "5PNNNNNNNNNN(BC)NNNNNNNNN" {
		t.Fatalf("unexpected patterns on FX497: %+v", meta497.FeatureRefs)
	}
}

func TestAutoCleanArchivedBAMsByAgeAndWatermark(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	acfg := &AnalysisCfg{
		ArchiveRoot:                  "/share/home/guests04/auto_deliver/results",
		AutoCleanBAMAfterDays:        7,
		AutoCleanBAMBelowShareFreeGB: 3400,
	}
	aState := &AnalysisState{
		Version: 1,
		Groups: map[string]*SampleGroupRecord{
			"OLD": {
				GroupKey:     "OLD",
				DisplayID:    "AM3HX601",
				Status:       analysisDone,
				ArchiveDir:   "/share/home/guests04/auto_deliver/results/AM3HX601",
				FinishedAt:   now.Add(-8 * 24 * time.Hour),
				Deliverables: map[string]string{"web_summary": "/share/home/guests04/auto_deliver/results/AM3HX601/outs/web_summary.html", "bam": "/share/home/guests04/auto_deliver/results/AM3HX601/outs/possorted_genome_bam.bam"},
			},
			"MID": {
				GroupKey:     "MID",
				DisplayID:    "AM3HX602",
				Status:       analysisDone,
				ArchiveDir:   "/share/home/guests04/auto_deliver/results/AM3HX602",
				FinishedAt:   now.Add(-2 * 24 * time.Hour),
				Deliverables: map[string]string{"web_summary": "/share/home/guests04/auto_deliver/results/AM3HX602/outs/web_summary.html", "bam": "/share/home/guests04/auto_deliver/results/AM3HX602/outs/possorted_genome_bam.bam"},
			},
			"NEW": {
				GroupKey:     "NEW",
				DisplayID:    "AM3HX603",
				Status:       analysisDone,
				ArchiveDir:   "/share/home/guests04/auto_deliver/results/AM3HX603",
				FinishedAt:   now.Add(-2 * time.Hour),
				Deliverables: map[string]string{"web_summary": "/share/home/guests04/auto_deliver/results/AM3HX603/outs/web_summary.html", "bam": "/share/home/guests04/auto_deliver/results/AM3HX603/outs/possorted_genome_bam.bam"},
			},
			"RUNNING": {
				GroupKey:   "RUNNING",
				DisplayID:  "AM3HX604",
				Status:     analysisRunning,
				ArchiveDir: "/share/home/guests04/auto_deliver/results/AM3HX604",
			},
			"UNSAFE": {
				GroupKey:   "UNSAFE",
				DisplayID:  "BAD",
				Status:     analysisDone,
				ArchiveDir: "/share/home/guests04/auto_deliver/results",
				FinishedAt: now.Add(-30 * 24 * time.Hour),
			},
		},
	}
	const gb = int64(1024 * 1024 * 1024)
	remote := &fakeSGERemote{
		bamBytes: map[string]int64{
			"/share/home/guests04/auto_deliver/results/AM3HX601": 60 * gb,
			"/share/home/guests04/auto_deliver/results/AM3HX602": 100 * gb,
			"/share/home/guests04/auto_deliver/results/AM3HX603": 80 * gb,
		},
	}
	// Start at 3300 GB (< 3400 watermark):
	// - OLD (8d old, 60GB) cleans due to age -> free becomes 3360 GB (still < 3400!)
	// - MID (2d old, 100GB) cleans due to low watermark -> free becomes 3460 GB (>= 3400!)
	// - NEW (2h old) is NOT expired and free >= 3400 -> stays untouched!
	// - RUNNING and UNSAFE (ArchiveRoot itself) stay untouched!
	snap := &ClusterSnapshot{ShareFreeGB: 3300, HomeUsageGB: 500}
	autoCleanArchivedBAMs(context.Background(), remote, acfg, aState, snap, now)

	if aState.Groups["OLD"].BAMCleanedAt.IsZero() || aState.Groups["OLD"].Deliverables["bam"] != "" {
		t.Fatalf("expected OLD BAM cleaned, got %+v", aState.Groups["OLD"])
	}
	if aState.Groups["MID"].BAMCleanedAt.IsZero() || aState.Groups["MID"].Deliverables["bam"] != "" {
		t.Fatalf("expected MID BAM cleaned to recover watermark, got %+v", aState.Groups["MID"])
	}
	if !aState.Groups["NEW"].BAMCleanedAt.IsZero() || aState.Groups["NEW"].Deliverables["bam"] == "" {
		t.Fatalf("expected NEW BAM preserved once watermark recovered, got %+v", aState.Groups["NEW"])
	}
	if !aState.Groups["RUNNING"].BAMCleanedAt.IsZero() || !aState.Groups["UNSAFE"].BAMCleanedAt.IsZero() {
		t.Fatalf("expected RUNNING and UNSAFE untouched")
	}
	if snap.ShareFreeGB != 3460 {
		t.Fatalf("expected snap.ShareFreeGB=3460 after freeing 160GB, got %d", snap.ShareFreeGB)
	}
}

func TestSkySeqVendorAndSubSampleIndependentRouting(t *testing.T) {
	// 1. Foxmail empty-top forward + SkySeq CSV attachment ("样本编号,外部样本编号,子文库,index,数据产量（Gb）")
	csvBody := "样本编号,外部样本编号,子文库,index,数据产量（Gb）,测序平台,数据传输路径\n" +
		"JZ26356490,AM5CFX506-1,AM5CFX506-1,TACGCGAG-ATTTGCCC,132.27,真迈SURFSeq Q,tos://skyseq-product-tos/C2101121529294421883/YZKJ-20261218-L-01-2026-12-230720\n" +
		"JZ26356491,AM5CFX506-2,AM5CFX506-2,CCGATGAA-GTTTGTTT,145.78,真迈SURFSeq Q,tos://skyseq-product-tos/C2101121529294421883/YZKJ-20261218-L-01-2026-12-230720\n"
	mail := &Mail{
		Subject:      "Fw: 【闪测商城】您的订单YZKJ-20261218-L-01样本原始数据传输已就绪",
		SenderDomain: "example.com",
		BodyText: " \n\n\n发件人： Notification\n发送时间： 2026-12-23 07:34\n主题： 【闪测商城】您的订单YZKJ-20261218-L-01样本原始数据传输已就绪\n" +
			"本次下机数据路径：\ntos://skyseq-product-tos/C2101121529294421883/YZKJ-20261218-L-01-2026-12-230720\n" +
			"JZ26356490 AM5CFX506-1 100.0 132.27\nJZ26356491 AM5CFX506-2 100.0 145.78\n",
		Attachments: []Attachment{
			{Filename: "DQR-YZKJ-20261218-L-01.csv", ContentType: "text/csv", Data: []byte(csvBody)},
		},
	}
	vendors := map[string]*VendorCfg{
		"skyseq": {
			Enabled:         true,
			SenderDomains:   []string{"skyseq.com", "example.com"},
			BucketAllowlist: []string{"skyseq-product-tos"},
			Server: VendorServerCfg{
				DownloadRoot: "/share/home/guests04/auto_deliver/raw/skyseq",
				Tosutil:      "/share/home/download_user/tools/tosutil",
				MD5File:      "MD5.txt",
				VerifySubdir: "auto",
				AutoRename:   true,
			},
		},
	}
	groups, err := ClassifyAll(mail, vendors)
	if err != nil || len(groups) != 1 || groups[0].Vendor != "skyseq" {
		t.Fatalf("ClassifyAll skyseq failed: groups=%+v err=%v", groups, err)
	}
	meta := ParseMailMetadata(mail)
	if len(meta.UnknownSamples) != 0 || len(meta.Samples) != 2 {
		t.Fatalf("expected 2 clean samples and 0 unknown samples (JZ internal IDs must be ignored), got samples=%+v unknown=%+v", meta.Samples, meta.UnknownSamples)
	}
	if meta.EstimatedGB < 278.0 || meta.EstimatedGB > 278.1 {
		t.Fatalf("expected EstimatedGB=278.05, got %.2f", meta.EstimatedGB)
	}

	// 2. SkySeq FASTQ naming: Sample_JZ26356490-AM5CFX506-1-AM5CFX506-1/JZ26356490-AM5CFX506-1-AM5CFX506-1_combined_R1/R2.fastq.gz
	entries, _, err := BuildRenamePlan([]string{
		"YZKJ-20261218-L-01-2026-12-230720/Sample_JZ26356490-AM5CFX506-1-AM5CFX506-1/JZ26356490-AM5CFX506-1-AM5CFX506-1_combined_R1.fastq.gz",
		"YZKJ-20261218-L-01-2026-12-230720/Sample_JZ26356490-AM5CFX506-1-AM5CFX506-1/JZ26356490-AM5CFX506-1-AM5CFX506-1_combined_R2.fastq.gz",
		"YZKJ-20261218-L-01-2026-12-230720/Sample_JZ26356491-AM5CFX506-2-AM5CFX506-2/JZ26356491-AM5CFX506-2-AM5CFX506-2_combined_R1.fastq.gz",
		"YZKJ-20261218-L-01-2026-12-230720/Sample_JZ26356491-AM5CFX506-2-AM5CFX506-2/JZ26356491-AM5CFX506-2-AM5CFX506-2_combined_R2.fastq.gz",
	})
	if err != nil || len(entries) != 4 {
		t.Fatalf("BuildRenamePlan failed: entries=%d err=%v", len(entries), err)
	}

	// 3. Ingest into AnalysisState -> must form TWO independent groups (5GEMX-506-1 & 5GEMX-506-2),
	//    inherit Mouse species from parent FX506 in Shimo while honoring local expected_roles=["gex"] override!
	aState := &AnalysisState{Version: 1, IngestedManifest: map[string]time.Time{}, Groups: map[string]*SampleGroupRecord{}}
	_, err = aState.IngestManifest(RenameManifest{
		Version:     1,
		TaskID:      "t_skyseq",
		Vendor:      "skyseq",
		DeliveryDir: "/share/home/guests04/auto_deliver/raw/skyseq/deliveries/t_skyseq/att1",
		Entries:     entries,
	}, "/tmp/m1.json")
	if err != nil || len(aState.Groups) != 2 {
		t.Fatalf("expected 2 independent groups, got %d err=%v", len(aState.Groups), err)
	}
	shimoProv, err := ParseShimoTableBytes("shimo.tsv", []byte("测序标号\t物种名称\t建库类型\t预期文库\t客户单位\t样品名称\nFX506\t小鼠\tGEM-X 5'+TB\tbcr,gex,tcr\t中肿\tA678+\n"))
	if err != nil {
		t.Fatal(err)
	}
	localProv := &LocalMetadataProvider{
		byKey: map[string]SampleMetadata{
			"AM5CFX506-1": {SampleID: "AM5CFX506-1", ExpectedRoles: []string{"gex"}},
			"AM5CFX506-2": {SampleID: "AM5CFX506-2", ExpectedRoles: []string{"gex"}},
		},
	}
	chained := &ChainedMetadataProvider{Providers: []MetadataProvider{localProv, shimoProv}}
	for _, gk := range []string{"5GEMX-506-1", "5GEMX-506-2"} {
		g := aState.Groups[gk]
		if g == nil {
			t.Fatalf("missing group %s", gk)
		}
		rawID, oaID := g.PrimarySampleIDs()
		m, ok, err := chained.Lookup(context.Background(), rawID, oaID)
		if err != nil || !ok {
			t.Fatalf("lookup %s failed: ok=%v err=%v", gk, ok, err)
		}
		g.Metadata = &m
		g.RecomputeReadiness()
		if g.Status != analysisReady || g.Metadata.Species != "Mus_musculus" {
			t.Fatalf("group %s expected ready Mouse GEX-only, got status=%s species=%q missing=%v", gk, g.Status, g.Metadata.Species, g.MissingRoles)
		}
	}
}

func TestDuplicateVendorFollowupMailAndLibraryDedup(t *testing.T) {
	sc1, _ := ParseSampleCode("AM5CFX505")
	sc2, _ := ParseSampleCode("AM5TFX505")
	existing := &Task{
		ID:      strings.Repeat("1", 64),
		Vendor:  "novogene",
		Address: "oss://novo-china-region/X101/X101-J063",
		Status:  taskDone,
		Samples: []SampleCodeInfo{sc1, sc2},
	}

	// 1. PM follow-up report email with exact same samples (or no new samples) and IsSupplement=false must NOT create a duplicate batch task.
	if shouldCreateRedeliveryBatch(existing, MailMetadata{IsSupplement: false, Samples: []SampleCodeInfo{sc1, sc2}}) {
		t.Fatal("expected duplicate PM report mail with identical samples NOT to create redelivery batch")
	}
	if shouldCreateRedeliveryBatch(existing, MailMetadata{IsSupplement: false}) {
		t.Fatal("expected non-supplement PM follow-up mail without sample list NOT to create redelivery batch when existing has verified samples")
	}
	// 2. Genuine supplement mail or new sample arriving on shared bucket MUST create a redelivery batch.
	if !shouldCreateRedeliveryBatch(existing, MailMetadata{IsSupplement: true}) {
		t.Fatal("expected explicit supplement mail to create redelivery batch")
	}
	scNew, _ := ParseSampleCode("AM5CFX508")
	if !shouldCreateRedeliveryBatch(existing, MailMetadata{IsSupplement: false, Samples: []SampleCodeInfo{sc1, scNew}}) {
		t.Fatal("expected mail introducing new sample AM5CFX508 to create redelivery batch")
	}

	// 3. DeduplicateGroupLibraries strips duplicate FastqDirs ingested from a redundant same-URI batch task.
	tPrimary := &Task{
		ID:              strings.Repeat("a", 64),
		Vendor:          "novogene",
		Address:         "oss://novo-china-region/X101/X101-J063",
		Status:          taskDone,
		OutputDir:       "/share/raw/novogene/deliveries/" + strings.Repeat("a", 64) + "/att1",
		StandardizedDir: "/share/raw/novogene/deliveries/" + strings.Repeat("a", 64) + "/att1/standardized",
		Samples:         []SampleCodeInfo{sc1, sc2},
		UpdatedAt:       time.Date(2026, 12, 23, 5, 0, 0, 0, time.UTC),
	}
	tDup := &Task{
		ID:              strings.Repeat("b", 64),
		Vendor:          "novogene",
		Address:         "oss://novo-china-region/X101/X101-J063",
		BatchKey:        "20261223T080000Z-dup12345",
		Status:          taskDone,
		OutputDir:       "/share/raw/novogene/deliveries/" + strings.Repeat("b", 64) + "/att2",
		StandardizedDir: "/share/raw/novogene/deliveries/" + strings.Repeat("b", 64) + "/att2/standardized",
		Samples:         []SampleCodeInfo{sc1, sc2},
		UpdatedAt:       time.Date(2026, 12, 23, 8, 0, 0, 0, time.UTC),
	}
	dlState := &State{
		Version:  stateVersion,
		Tasks:    map[string]*Task{tPrimary.ID: tPrimary, tDup.ID: tDup},
		Messages: map[string]*MessageState{},
	}
	aState := newAnalysisState()
	_, _ = aState.IngestManifest(RenameManifest{
		TaskID:      tPrimary.ID,
		Vendor:      "novogene",
		DeliveryDir: tPrimary.OutputDir,
		Entries: []RenameEntry{
			{SampleID: "AM5CFX505", Read: "R1", StandardRelPath: "standardized/AM5CFX505/AM5CFX505_S1_L001_R1_001.fastq.gz"},
			{SampleID: "AM5CFX505", Read: "R2", StandardRelPath: "standardized/AM5CFX505/AM5CFX505_S1_L001_R2_001.fastq.gz"},
			{SampleID: "AM5TFX505", Read: "R1", StandardRelPath: "standardized/AM5TFX505/AM5TFX505_S1_L001_R1_001.fastq.gz"},
			{SampleID: "AM5TFX505", Read: "R2", StandardRelPath: "standardized/AM5TFX505/AM5TFX505_S1_L001_R2_001.fastq.gz"},
		},
	}, tPrimary.StandardizedDir+"/rename-manifest.json")
	_, _ = aState.IngestManifest(RenameManifest{
		TaskID:      tDup.ID,
		Vendor:      "novogene",
		DeliveryDir: tDup.OutputDir,
		Entries: []RenameEntry{
			{SampleID: "AM5CFX505", Read: "R1", StandardRelPath: "standardized/AM5CFX505/AM5CFX505_S1_L001_R1_001.fastq.gz"},
			{SampleID: "AM5CFX505", Read: "R2", StandardRelPath: "standardized/AM5CFX505/AM5CFX505_S1_L001_R2_001.fastq.gz"},
			{SampleID: "AM5TFX505", Read: "R1", StandardRelPath: "standardized/AM5TFX505/AM5TFX505_S1_L001_R1_001.fastq.gz"},
			{SampleID: "AM5TFX505", Read: "R2", StandardRelPath: "standardized/AM5TFX505/AM5TFX505_S1_L001_R2_001.fastq.gz"},
		},
	}, tDup.StandardizedDir+"/rename-manifest.json")

	pruned := aState.DeduplicateGroupLibraries(dlState)
	if pruned != 1 {
		t.Fatalf("expected 1 group pruned, got %d", pruned)
	}
	grp := aState.Groups["5GEMX-505"]
	if len(grp.Libraries["gex"].FastqDirs) != 1 || len(grp.Libraries["tcr"].FastqDirs) != 1 {
		t.Fatalf("expected 1 deduplicated FastqDir per library, got gex=%v tcr=%v", grp.Libraries["gex"].FastqDirs, grp.Libraries["tcr"].FastqDirs)
	}
}





