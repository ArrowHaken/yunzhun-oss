package main

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
)

const (
	pipelineCellRangerCountV9          = "cellranger_count_v9"
	pipelineCellRangerCountV7          = "cellranger_count_v7"
	pipelineCellRangerMultiV9          = "cellranger_multi_v9"
	pipelineCellRangerMultiV7          = "cellranger_multi_v7"
	pipelineCellRangerFlexV9           = "cellranger_flex_v9"
	pipelineCellRangerFlexSingleplexV9 = "cellranger_flex_singleplex_v9"
	pipelineCellRangerATAC             = "cellranger_atac"
	pipelineCellRangerARC              = "cellranger_arc"
	pipelineDNBC4ToolsRNA              = "dnbc4tools_rna"
)

// ToolPathsCfg stores absolute paths to Yunzhun cluster bioinformatics executables.
type ToolPathsCfg struct {
	CellRanger9    string `yaml:"cellranger_9,omitempty" json:"cellranger_9,omitempty"`
	CellRanger7    string `yaml:"cellranger_7,omitempty" json:"cellranger_7,omitempty"`
	CellRangerATAC string `yaml:"cellranger_atac,omitempty" json:"cellranger_atac,omitempty"`
	CellRangerARC  string `yaml:"cellranger_arc,omitempty" json:"cellranger_arc,omitempty"`
	DNBC4Tools     string `yaml:"dnbc4tools,omitempty" json:"dnbc4tools,omitempty"`
}

func defaultToolPaths() ToolPathsCfg {
	return ToolPathsCfg{
		CellRanger9:    "/share/apps/10x/cellranger-9.0.1/cellranger",
		CellRanger7:    "/share/apps/10x/cellranger-7.1.0/cellranger",
		CellRangerATAC: "/share/apps/10x/cellranger-atac-2.1.0/cellranger-atac",
		CellRangerARC:  "/share/apps/10x/cellranger-arc-2.0.2/cellranger-arc",
		DNBC4Tools:     "/share/apps/biosoft/huada/dnbc4tools3.0/dnbc4tools",
	}
}

func resolveToolPaths(custom ToolPathsCfg) ToolPathsCfg {
	d := defaultToolPaths()
	if strings.TrimSpace(custom.CellRanger9) != "" {
		d.CellRanger9 = strings.TrimSpace(custom.CellRanger9)
	}
	if strings.TrimSpace(custom.CellRanger7) != "" {
		d.CellRanger7 = strings.TrimSpace(custom.CellRanger7)
	}
	if strings.TrimSpace(custom.CellRangerATAC) != "" {
		d.CellRangerATAC = strings.TrimSpace(custom.CellRangerATAC)
	}
	if strings.TrimSpace(custom.CellRangerARC) != "" {
		d.CellRangerARC = strings.TrimSpace(custom.CellRangerARC)
	}
	if strings.TrimSpace(custom.DNBC4Tools) != "" {
		d.DNBC4Tools = strings.TrimSpace(custom.DNBC4Tools)
	}
	return d
}

// PipelinePlan is the fully resolved, deterministic execution plan for one sample group.
type PipelinePlan struct {
	GroupKey          string
	DisplayID         string
	RunID             string
	PipelineOutputID  string // Clean sample output ID without timestamp suffix (e.g. AM5CFX486)
	JobName           string
	Pipeline          string
	ToolPath          string
	ReferencePath     string
	VDJReferencePath  string
	TargetNode        string
	LocalCores        int
	LocalMemGB        int
	NiceLevel         int
	InputDirs         []string          // Read-only FASTQ directories on /share
	AuxFiles          map[string]string // filename (inside WorkDir) -> content (e.g. multi_config.csv)
	CommandArgs       []string          // Exact command + arguments to run inside WorkDir
	WorkDir           string            // Node-local SSD scratch dir (e.g. /share1/node-01/guests04/work/<run>)
	ScriptDir         string            // Persistent script/log/result dir on /share
	ArchiveDir        string            // Final archive dir on /share
	OutputSubdir      string            // Relative directory inside WorkDir/<RunID> to archive ("outs" or "output")
	RequiredOutputs   []string          // Relative paths inside WorkDir/<RunID> that must exist before archiving
	MetricsCSVRelPath string            // Relative path inside ArchiveDir for metrics parsing (if applicable)
	CleanupWorkDir    bool
}

var unsafeRunIDChars = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

func sanitizeRunID(raw string) string {
	s := unsafeRunIDChars.ReplaceAllString(strings.TrimSpace(raw), "_")
	s = strings.Trim(s, "_-")
	if s == "" {
		s = "run"
	}
	if len(s) > 60 {
		s = s[:60]
	}
	return s
}

func sanitizeJobName(raw string) string {
	s := unsafeRunIDChars.ReplaceAllString(strings.TrimSpace(raw), "_")
	if s == "" || (s[0] >= '0' && s[0] <= '9') {
		s = "yz_" + s
	}
	if len(s) > 48 {
		s = s[:48]
	}
	return s
}

// BuildPipelinePlan routes a ready SampleGroupRecord to the exact Yunzhun standard pipeline
// (Cell Ranger 9.0.1 vs 7.1.0, multi, ATAC, ARC, or Huada dnbc4tools3.0).
func BuildPipelinePlan(group *SampleGroupRecord, cfg *AnalysisCfg, targetNode, runID string) (*PipelinePlan, error) {
	if group == nil {
		return nil, errors.New("nil sample group")
	}
	if cfg == nil {
		return nil, errors.New("nil analysis config")
	}
	if len(group.MissingRoles) > 0 {
		return nil, fmt.Errorf("sample group %s missing required libraries: %s", group.GroupKey, strings.Join(group.MissingRoles, ", "))
	}
	if group.Metadata == nil {
		return nil, fmt.Errorf("sample group %s missing metadata", group.GroupKey)
	}
	if strings.TrimSpace(targetNode) == "" {
		return nil, errors.New("target node is empty")
	}
	workRoot := cfg.workRootForNode(targetNode)
	if !path.IsAbs(workRoot) {
		return nil, fmt.Errorf("no absolute work root configured for node %q", targetNode)
	}
	if !path.IsAbs(cfg.ArchiveRoot) {
		return nil, fmt.Errorf("analysis.archive_root must be absolute, got %q", cfg.ArchiveRoot)
	}

	safeRun := sanitizeRunID(runID)
	cleanSampleOutID := sanitizeRunID(group.DisplayID)
	tools := resolveToolPaths(cfg.Tools)
	cores := cfg.LocalCores
	if cores <= 0 {
		cores = 8
	}
	memGB := cfg.LocalMemGB
	if memGB <= 0 {
		memGB = 64
	}
	nice := cfg.NiceLevel
	if nice < 0 {
		nice = 0
	}

	scriptRoot := cfg.ScriptRoot
	if scriptRoot == "" {
		scriptRoot = path.Join(cfg.ArchiveRoot, "_jobs")
	}
	plan := &PipelinePlan{
		GroupKey:         group.GroupKey,
		DisplayID:        group.DisplayID,
		RunID:            safeRun,
		PipelineOutputID: cleanSampleOutID,
		JobName:          sanitizeJobName("yz_" + group.DisplayID),
		TargetNode:       targetNode,
		LocalCores:       cores,
		LocalMemGB:       memGB,
		NiceLevel:        nice,
		AuxFiles:         map[string]string{},
		WorkDir:          path.Join(workRoot, safeRun),
		ScriptDir:        path.Join(scriptRoot, safeRun),
		ArchiveDir:       path.Join(cfg.ArchiveRoot, cleanSampleOutID),
		CleanupWorkDir:   cfg.CleanupWorkDir,
	}

	// Collect all input directories for pre-flight read check.
	seenDirs := map[string]bool{}
	for _, lib := range group.Libraries {
		for _, d := range lib.FastqDirs {
			if !seenDirs[d] {
				seenDirs[d] = true
				plan.InputDirs = append(plan.InputDirs, d)
			}
		}
	}
	sort.Strings(plan.InputDirs)

	// Determine effective force-cells (explicit sample metadata overrides B-grade default).
	forceCells := group.Metadata.ForceCells
	if forceCells <= 0 && cfg.ForceCellsOnGradeB > 0 && strings.EqualFold(strings.TrimSpace(group.Metadata.Grade), "B") {
		forceCells = cfg.ForceCellsOnGradeB
	}

	// Select pipeline type.
	pipeline, err := selectPipelineType(group)
	if err != nil {
		return nil, err
	}
	plan.Pipeline = pipeline

	resolveModalityRef := func(modality, custom string) (string, error) {
		if strings.TrimSpace(custom) != "" {
			if !path.IsAbs(custom) {
				return "", fmt.Errorf("custom reference %q must be an absolute path", custom)
			}
			return strings.TrimSpace(custom), nil
		}
		return ResolveReference(group.Metadata.Species, modality, cfg.GenomeRefs)
	}

	switch pipeline {
	case pipelineCellRangerCountV9, pipelineCellRangerCountV7:
		gex := group.Libraries["gex"]
		if gex == nil || len(gex.FastqDirs) == 0 {
			return nil, fmt.Errorf("group %s missing GEX library for cellranger count", group.GroupKey)
		}
		ref, err := resolveModalityRef("gex", group.Metadata.CustomTranscriptome)
		if err != nil {
			return nil, err
		}
		tool := tools.CellRanger7
		isV9 := pipeline == pipelineCellRangerCountV9
		if isV9 {
			tool = tools.CellRanger9
		}
		args := []string{
			tool, "count",
			"--id=" + cleanSampleOutID,
			"--transcriptome=" + ref,
			"--fastqs=" + strings.Join(gex.FastqDirs, ","),
			"--sample=" + gex.SampleID,
		}
		// CRITICAL (verified on Yunzhun master01):
		// cellranger-9.0.1 REQUIRES --create-bam=<true|false>; cellranger-7.1.0 DOES NOT accept --create-bam.
		if isV9 {
			args = append(args, "--create-bam=true")
		}
		if forceCells > 0 {
			args = append(args, fmt.Sprintf("--force-cells=%d", forceCells))
		}
		args = append(args,
			fmt.Sprintf("--localcores=%d", cores),
			fmt.Sprintf("--localmem=%d", memGB),
		)
		plan.ToolPath = tool
		plan.ReferencePath = ref
		plan.CommandArgs = args
		plan.OutputSubdir = "outs"
		plan.RequiredOutputs = []string{
			"outs/filtered_feature_bc_matrix",
			"outs/web_summary.html",
			"outs/possorted_genome_bam.bam",
			"outs/metrics_summary.csv",
		}
		plan.MetricsCSVRelPath = "outs/metrics_summary.csv"

	case pipelineCellRangerMultiV9, pipelineCellRangerMultiV7:
		gex := group.Libraries["gex"]
		if gex == nil || len(gex.FastqDirs) == 0 {
			return nil, fmt.Errorf("group %s missing GEX library for cellranger multi", group.GroupKey)
		}
		gexRef, err := resolveModalityRef("gex", group.Metadata.CustomTranscriptome)
		if err != nil {
			return nil, err
		}
		hasVDJ := group.Libraries["tcr"] != nil || group.Libraries["bcr"] != nil
		hasFeature := group.Libraries["protein"] != nil || group.Libraries["crispr"] != nil
		var vdjRef string
		if hasVDJ {
			vdjRef, err = resolveModalityRef("vdj", group.Metadata.CustomVDJRef)
			if err != nil {
				return nil, err
			}
		}
		var featureRef string
		if hasFeature {
			if strings.TrimSpace(group.Metadata.CustomFeatureRef) != "" {
				featureRef = strings.TrimSpace(group.Metadata.CustomFeatureRef)
				if !path.IsAbs(featureRef) {
					return nil, fmt.Errorf("group %s has protein/CRISPR library but custom_feature_ref %q is not an absolute path", group.GroupKey, featureRef)
				}
			} else if len(group.Metadata.FeatureRefs) > 0 {
				frefCSV, err := RenderFeatureRefCSV(group.Metadata.FeatureRefs)
				if err != nil {
					return nil, fmt.Errorf("group %s invalid feature_refs: %w", group.GroupKey, err)
				}
				plan.AuxFiles["feature_ref.csv"] = frefCSV
				featureRef = path.Join(plan.WorkDir, "feature_ref.csv")
			} else {
				return nil, fmt.Errorf("group %s has protein/CRISPR library but lacks an absolute custom_feature_ref CSV or Shimo 抗体标签或蛋白信息 entries", group.GroupKey)
			}
		}

		isV9 := pipeline == pipelineCellRangerMultiV9
		tool := tools.CellRanger7
		if isV9 {
			tool = tools.CellRanger9
		}
		var csv strings.Builder
		csv.WriteString("[gene-expression]\n")
		fmt.Fprintf(&csv, "reference,%s\n", gexRef)
		if isV9 {
			csv.WriteString("create-bam,true\n")
		}
		if forceCells > 0 {
			fmt.Fprintf(&csv, "force-cells,%d\n", forceCells)
		}
		if hasVDJ {
			csv.WriteString("\n[vdj]\n")
			fmt.Fprintf(&csv, "reference,%s\n", vdjRef)
		}
		if hasFeature {
			csv.WriteString("\n[feature]\n")
			fmt.Fprintf(&csv, "reference,%s\n", featureRef)
		}
		csv.WriteString("\n[libraries]\nfastq_id,fastqs,feature_types\n")
		writeMultiLibRows(&csv, gex, "Gene Expression")
		writeMultiLibRows(&csv, group.Libraries["tcr"], "VDJ-T")
		writeMultiLibRows(&csv, group.Libraries["bcr"], "VDJ-B")
		writeMultiLibRows(&csv, group.Libraries["protein"], "Antibody Capture")
		writeMultiLibRows(&csv, group.Libraries["crispr"], "CRISPR Guide Capture")

		multiCSV := path.Join(plan.WorkDir, "multi_config.csv")
		plan.AuxFiles["multi_config.csv"] = csv.String()
		plan.ToolPath = tool
		plan.ReferencePath = gexRef
		plan.VDJReferencePath = vdjRef
		plan.CommandArgs = []string{
			tool, "multi",
			"--id=" + cleanSampleOutID,
			"--csv=" + multiCSV,
			fmt.Sprintf("--localcores=%d", cores),
			fmt.Sprintf("--localmem=%d", memGB),
		}
		plan.OutputSubdir = "outs"
		plan.RequiredOutputs = []string{
			"outs/per_sample_outs",
		}
		plan.MetricsCSVRelPath = path.Join("outs", "per_sample_outs", cleanSampleOutID, "metrics_summary.csv")

	case pipelineCellRangerFlexV9, pipelineCellRangerFlexSingleplexV9:
		flexLib := group.Libraries["flex"]
		if flexLib == nil {
			flexLib = group.Libraries["gex"]
		}
		if flexLib == nil || len(flexLib.FastqDirs) == 0 {
			return nil, fmt.Errorf("group %s missing FASTQ library for cellranger Flex", group.GroupKey)
		}
		gexRef, err := resolveModalityRef("gex", group.Metadata.CustomTranscriptome)
		if err != nil {
			return nil, err
		}
		probeSet, err := resolveModalityRef("flex_probe_set", group.Metadata.CustomProbeSet)
		if err != nil {
			return nil, err
		}
		isMultiplex := pipeline == pipelineCellRangerFlexV9
		var flexSamples []FlexSubSample
		if isMultiplex {
			flexSamples, err = NormalizeAndValidateFlexSamples(group.Metadata.FlexSamples)
			if err != nil {
				return nil, fmt.Errorf("group %s invalid Flex sub-samples: %w", group.GroupKey, err)
			}
		}

		tool := tools.CellRanger9
		var csv strings.Builder
		csv.WriteString("[gene-expression]\n")
		fmt.Fprintf(&csv, "reference,%s\n", gexRef)
		fmt.Fprintf(&csv, "probe-set,%s\n", probeSet)
		csv.WriteString("create-bam,true\n")
		// Verified against cellranger-9.0.1 cr_lib: for multiplex Flex, force-cells is only allowed in [samples].
		if !isMultiplex && forceCells > 0 {
			fmt.Fprintf(&csv, "force-cells,%d\n", forceCells)
		}
		csv.WriteString("\n[libraries]\nfastq_id,fastqs,feature_types\n")
		writeMultiLibRows(&csv, flexLib, "Gene Expression")

		reqOuts := []string{"outs/per_sample_outs"}
		metricsRel := path.Join("outs", "per_sample_outs", cleanSampleOutID, "metrics_summary.csv")
		if isMultiplex {
			if forceCells > 0 {
				csv.WriteString("\n[samples]\nsample_id,probe_barcode_ids,force_cells\n")
				for _, sub := range flexSamples {
					fmt.Fprintf(&csv, "%s,%s,%d\n", sub.SampleID, sub.ProbeBarcodeIDs, forceCells)
					reqOuts = append(reqOuts, path.Join("outs", "per_sample_outs", sub.SampleID, "web_summary.html"))
				}
			} else {
				csv.WriteString("\n[samples]\nsample_id,probe_barcode_ids\n")
				for _, sub := range flexSamples {
					fmt.Fprintf(&csv, "%s,%s\n", sub.SampleID, sub.ProbeBarcodeIDs)
					reqOuts = append(reqOuts, path.Join("outs", "per_sample_outs", sub.SampleID, "web_summary.html"))
				}
			}
			metricsRel = path.Join("outs", "per_sample_outs", flexSamples[0].SampleID, "metrics_summary.csv")
		} else {
			reqOuts = append(reqOuts, path.Join("outs", "per_sample_outs", cleanSampleOutID, "web_summary.html"))
		}

		multiCSV := path.Join(plan.WorkDir, "multi_config.csv")
		plan.AuxFiles["multi_config.csv"] = csv.String()
		plan.ToolPath = tool
		plan.ReferencePath = gexRef
		plan.CommandArgs = []string{
			tool, "multi",
			"--id=" + cleanSampleOutID,
			"--csv=" + multiCSV,
			fmt.Sprintf("--localcores=%d", cores),
			fmt.Sprintf("--localmem=%d", memGB),
		}
		plan.OutputSubdir = "outs"
		plan.RequiredOutputs = reqOuts
		plan.MetricsCSVRelPath = metricsRel

	case pipelineCellRangerATAC:
		atac := group.Libraries["atac"]
		if atac == nil || len(atac.FastqDirs) == 0 {
			return nil, fmt.Errorf("group %s missing ATAC library", group.GroupKey)
		}
		ref, err := resolveModalityRef("atac", group.Metadata.CustomTranscriptome)
		if err != nil {
			return nil, err
		}
		plan.ToolPath = tools.CellRangerATAC
		plan.ReferencePath = ref
		plan.CommandArgs = []string{
			tools.CellRangerATAC, "count",
			"--id=" + cleanSampleOutID,
			"--reference=" + ref,
			"--fastqs=" + strings.Join(atac.FastqDirs, ","),
			"--sample=" + atac.SampleID,
			fmt.Sprintf("--localcores=%d", cores),
			fmt.Sprintf("--localmem=%d", memGB),
		}
		plan.OutputSubdir = "outs"
		plan.RequiredOutputs = []string{
			"outs/web_summary.html",
			"outs/filtered_peak_bc_matrix",
		}
		plan.MetricsCSVRelPath = "outs/summary.csv"

	case pipelineCellRangerARC:
		gex := group.Libraries["multiome_gex"]
		atac := group.Libraries["multiome_atac"]
		if gex == nil || atac == nil || len(gex.FastqDirs) == 0 || len(atac.FastqDirs) == 0 {
			return nil, fmt.Errorf("group %s requires both multiome_gex and multiome_atac libraries", group.GroupKey)
		}
		ref, err := resolveModalityRef("multiome", group.Metadata.CustomTranscriptome)
		if err != nil {
			return nil, err
		}
		var csv strings.Builder
		csv.WriteString("fastqs,sample,library_type\n")
		for _, d := range gex.FastqDirs {
			fmt.Fprintf(&csv, "%s,%s,Gene Expression\n", d, gex.SampleID)
		}
		for _, d := range atac.FastqDirs {
			fmt.Fprintf(&csv, "%s,%s,Chromatin Accessibility\n", d, atac.SampleID)
		}
		libCSV := path.Join(plan.WorkDir, "libraries.csv")
		plan.AuxFiles["libraries.csv"] = csv.String()
		plan.ToolPath = tools.CellRangerARC
		plan.ReferencePath = ref
		plan.CommandArgs = []string{
			tools.CellRangerARC, "count",
			"--id=" + cleanSampleOutID,
			"--reference=" + ref,
			"--libraries=" + libCSV,
			fmt.Sprintf("--localcores=%d", cores),
			fmt.Sprintf("--localmem=%d", memGB),
		}
		plan.OutputSubdir = "outs"
		plan.RequiredOutputs = []string{
			"outs/web_summary.html",
			"outs/filtered_feature_bc_matrix",
		}
		plan.MetricsCSVRelPath = "outs/summary.csv"

	case pipelineDNBC4ToolsRNA:
		cdna := group.Libraries["huada_cdna"]
		oligo := group.Libraries["huada_oligo"]
		if cdna == nil || oligo == nil {
			return nil, fmt.Errorf("group %s requires both CMGI (huada_cdna) and OMGI (huada_oligo)", group.GroupKey)
		}
		if len(cdna.R1Files) == 0 || len(cdna.R1Files) != len(cdna.R2Files) {
			return nil, fmt.Errorf("group %s CMGI R1/R2 mismatch (r1=%d r2=%d)", group.GroupKey, len(cdna.R1Files), len(cdna.R2Files))
		}
		if len(oligo.R1Files) == 0 || len(oligo.R1Files) != len(oligo.R2Files) {
			return nil, fmt.Errorf("group %s OMGI R1/R2 mismatch (r1=%d r2=%d)", group.GroupKey, len(oligo.R1Files), len(oligo.R2Files))
		}
		ref, err := resolveModalityRef("huada_rna", group.Metadata.CustomTranscriptome)
		if err != nil {
			return nil, err
		}
		plan.ToolPath = tools.DNBC4Tools
		plan.ReferencePath = ref
		plan.CommandArgs = []string{
			tools.DNBC4Tools, "rna", "run",
			"--cDNAfastq1", strings.Join(cdna.R1Files, ","),
			"--cDNAfastq2", strings.Join(cdna.R2Files, ","),
			"--oligofastq1", strings.Join(oligo.R1Files, ","),
			"--oligofastq2", strings.Join(oligo.R2Files, ","),
			"--name", cleanSampleOutID,
			"--genomeDir", ref,
			"--outdir", plan.WorkDir,
			"--threads", fmt.Sprintf("%d", cores),
		}
		plan.OutputSubdir = "outs"
		plan.RequiredOutputs = []string{
			"outs/filter_matrix",
			path.Join("outs", cleanSampleOutID+"_scRNA_report.html"),
		}
		plan.MetricsCSVRelPath = "outs/metrics_summary.xls"

	default:
		return nil, fmt.Errorf("unsupported pipeline %q", pipeline)
	}

	return plan, nil
}

func selectPipelineType(group *SampleGroupRecord) (string, error) {
	if group.Metadata != nil && strings.TrimSpace(group.Metadata.PipelineOverride) != "" {
		override := strings.TrimSpace(group.Metadata.PipelineOverride)
		switch override {
		case pipelineCellRangerCountV9, pipelineCellRangerCountV7,
			pipelineCellRangerMultiV9, pipelineCellRangerMultiV7,
			pipelineCellRangerFlexV9, pipelineCellRangerFlexSingleplexV9,
			pipelineCellRangerATAC, pipelineCellRangerARC, pipelineDNBC4ToolsRNA:
			return override, nil
		default:
			return "", fmt.Errorf("unknown pipeline_override %q", override)
		}
	}

	if group.Libraries["huada_cdna"] != nil || group.Libraries["huada_oligo"] != nil {
		return pipelineDNBC4ToolsRNA, nil
	}
	if group.Libraries["huada_atac"] != nil {
		return "", fmt.Errorf("huada ATAC (%s) standard pipeline is not yet enabled; requires Yunzhun SOP", group.DisplayID)
	}
	if group.Libraries["flex"] != nil {
		if group.Metadata != nil && len(group.Metadata.FlexSamples) > 0 {
			return pipelineCellRangerFlexV9, nil
		}
		return "", fmt.Errorf("10x Flex (%s) requires sub-sample probe_barcode_ids configuration in Flex混样明细", group.DisplayID)
	}
	if group.Libraries["multiome_atac"] != nil || group.Libraries["multiome_gex"] != nil {
		return pipelineCellRangerARC, nil
	}
	if group.Libraries["atac"] != nil {
		return pipelineCellRangerATAC, nil
	}

	// 10x GEX (+/- VDJ/protein/CRISPR)
	hasExtra := group.Libraries["tcr"] != nil || group.Libraries["bcr"] != nil ||
		group.Libraries["protein"] != nil || group.Libraries["crispr"] != nil
	if hasExtra {
		if group.IsGEMX {
			return pipelineCellRangerMultiV9, nil
		}
		return pipelineCellRangerMultiV7, nil
	}
	if group.Libraries["gex"] != nil {
		if group.IsGEMX {
			return pipelineCellRangerCountV9, nil
		}
		return pipelineCellRangerCountV7, nil
	}
	return "", fmt.Errorf("cannot route sample group %s: no recognized library roles", group.GroupKey)
}

func writeMultiLibRows(b *strings.Builder, lib *LibraryDelivery, featureType string) {
	if lib == nil {
		return
	}
	for _, d := range lib.FastqDirs {
		fmt.Fprintf(b, "%s,%s,%s\n", lib.SampleID, d, featureType)
	}
}

// RenderWrapperScript emits a read/write-separated SGE job script (LF endings):
//   - reads raw standardized FASTQ read-only from /share
//   - executes inside node-local WorkDir under `nice -n <N>` with strict core/mem limits
//   - verifies required deliverables, atomically archives outs/ to /share, writes result.json
//   - removes bulky intermediate WorkDir (e.g. SC_RNA_COUNTER_CS/) upon verified archival.
func RenderWrapperScript(plan *PipelinePlan) (string, error) {
	if plan == nil {
		return "", errors.New("nil pipeline plan")
	}
	for _, p := range []string{plan.WorkDir, plan.ScriptDir, plan.ArchiveDir, plan.ToolPath} {
		if !path.IsAbs(p) || strings.ContainsAny(p, "\r\n\x00") {
			return "", fmt.Errorf("invalid absolute path %q in pipeline plan", p)
		}
	}
	if len(plan.CommandArgs) == 0 {
		return "", errors.New("empty command args")
	}

	var b strings.Builder
	b.WriteString("#!/bin/bash\n")
	fmt.Fprintf(&b, "#$ -S /bin/bash\n")
	fmt.Fprintf(&b, "#$ -j y\n")
	fmt.Fprintf(&b, "#$ -N %s\n", plan.JobName)
	fmt.Fprintf(&b, "#$ -o %s\n", path.Join(plan.ScriptDir, "sge.log"))
	b.WriteString("set -euo pipefail\n")
	b.WriteString("umask 022\n\n")

	outID := plan.PipelineOutputID
	if outID == "" {
		outID = plan.RunID
	}
	fmt.Fprintf(&b, "GROUP_KEY=%s\n", shellQuote(plan.GroupKey))
	fmt.Fprintf(&b, "DISPLAY_ID=%s\n", shellQuote(plan.DisplayID))
	fmt.Fprintf(&b, "RUN_ID=%s\n", shellQuote(plan.RunID))
	fmt.Fprintf(&b, "OUT_ID=%s\n", shellQuote(outID))
	fmt.Fprintf(&b, "PIPELINE=%s\n", shellQuote(plan.Pipeline))
	fmt.Fprintf(&b, "WORK_DIR=%s\n", shellQuote(plan.WorkDir))
	fmt.Fprintf(&b, "SCRIPT_DIR=%s\n", shellQuote(plan.ScriptDir))
	fmt.Fprintf(&b, "ARCHIVE_DIR=%s\n", shellQuote(plan.ArchiveDir))
	fmt.Fprintf(&b, "OUTPUT_SUBDIR=%s\n", shellQuote(plan.OutputSubdir))
	fmt.Fprintf(&b, "METRICS_CSV_REL=%s\n", shellQuote(plan.MetricsCSVRelPath))
	fmt.Fprintf(&b, "CLEANUP_WORK=%d\n", boolToInt(plan.CleanupWorkDir))
	b.WriteString("START_UTC=$(date -u +%Y-%m-%dT%H:%M:%SZ)\n")
	b.WriteString("HOST_NAME=$(hostname -s 2>/dev/null || hostname)\n")
	b.WriteString("STAGE='init'\n\n")

	b.WriteString(`write_result() {
  local st="$1"
  local rc="$2"
  local msg="$3"
  local end_utc
  end_utc=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  if command -v python3 >/dev/null 2>&1; then
    python3 - "$st" "$rc" "$msg" "$end_utc" <<'PY'
import csv, json, os, sys
status, rc, msg, end_utc = sys.argv[1], int(sys.argv[2]), sys.argv[3], sys.argv[4]
archive_dir = os.environ["ARCHIVE_DIR"]
script_dir = os.environ["SCRIPT_DIR"]
out_id = os.environ.get("OUT_ID", "")
metrics_rel = os.environ.get("METRICS_CSV_REL", "")
metrics = {}
if status == "done" and metrics_rel:
    mpath = os.path.join(archive_dir, metrics_rel)
    if os.path.isfile(mpath):
        try:
            delim = "\t" if mpath.lower().endswith((".xls", ".tsv")) else ","
            with open(mpath, "r", encoding="utf-8-sig", newline="") as f:
                rows = list(csv.reader(f, delimiter=delim))
            if len(rows) >= 2:
                headers = [h.strip() for h in rows[0]]
                if "Metric Name" in headers and "Metric Value" in headers:
                    # cellranger multi vertical 6-column format
                    ni, vi = headers.index("Metric Name"), headers.index("Metric Value")
                    ci = headers.index("Category") if "Category" in headers else -1
                    li = headers.index("Library Type") if "Library Type" in headers else -1
                    for r in rows[1:]:
                        if max(ni, vi) >= len(r):
                            continue
                        mk, mv = r[ni].strip(), r[vi].strip()
                        if not mk:
                            continue
                        cat = r[ci].strip() if 0 <= ci < len(r) else ""
                        lt = r[li].strip() if 0 <= li < len(r) else ""
                        if mk not in metrics or (cat == "Cells" and lt == "Gene Expression"):
                            metrics[mk] = mv
                else:
                    for k, v in zip(headers, rows[1]):
                        if k:
                            metrics[k] = v.strip()
                for alias, canon in [
                    ("Estimated number of cell", "Estimated Number of Cells"),
                    ("Estimated number of cells", "Estimated Number of Cells"),
                    ("Cells", "Estimated Number of Cells"),
                    ("Mean reads per cell", "Mean Reads per Cell"),
                    ("Mean raw read pairs per cell", "Mean Reads per Cell"),
                    ("Median genes per cell", "Median Genes per Cell"),
                    ("Median high-quality fragments per cell", "Median Genes per Cell"),
                    ("Valid barcodes", "Valid Barcodes"),
                    ("cDNA Valid barcodes", "Valid Barcodes"),
                    ("Sequencing saturation", "Sequencing Saturation"),
                    ("Reads mapped to genome", "Reads Mapped to Genome"),
                    ("Mapped to genome", "Reads Mapped to Genome"),
                    ("Confidently mapped read pairs", "Reads Mapped to Genome"),
                    ("Reads mapped confidently to transcriptome", "Reads Mapped Confidently to Transcriptome"),
                    ("Confidently mapped to transcriptome", "Reads Mapped Confidently to Transcriptome"),
                ]:
                    if alias in metrics and canon not in metrics and metrics[alias]:
                        metrics[canon] = metrics[alias]
                for pct_key in ("Valid Barcodes", "Sequencing Saturation", "Reads Mapped to Genome"):
                    raw_v = metrics.get(pct_key, "").strip()
                    if raw_v and "%" not in raw_v and raw_v.lower() != "nan":
                        try:
                            fv = float(raw_v)
                            if 0.0 <= fv <= 1.0:
                                metrics[pct_key] = f"{fv * 100:.1f}%"
                        except Exception:
                            pass
        except Exception:
            pass
deliverables = {}
if status == "done":
    per_sample = os.path.join("outs", "per_sample_outs", out_id) if out_id else ""
    huada_report = os.path.join("outs", f"{out_id}_scRNA_report.html") if out_id else ""
    candidates = [
        ("outs_dir", [os.environ["OUTPUT_SUBDIR"]]),
        ("web_summary", ["outs/web_summary.html"] + ([huada_report] if huada_report else []) + ([os.path.join(per_sample, "web_summary.html")] if per_sample else [])),
        ("filtered_matrix", ["outs/filtered_feature_bc_matrix", "outs/filtered_peak_bc_matrix", "outs/filter_matrix"] + ([os.path.join(per_sample, "count/sample_filtered_feature_bc_matrix")] if per_sample else [])),
        ("bam", ["outs/possorted_genome_bam.bam", "outs/possorted_bam.bam", "outs/anno_decon_sorted.bam"] + ([os.path.join(per_sample, "count/sample_alignments.bam")] if per_sample else [])),
        ("metrics_csv", [metrics_rel] if metrics_rel else []),
    ]
    for name, rels in candidates:
        for rel in rels:
                if rel:
                    full = os.path.join(archive_dir, rel)
                    if os.path.exists(full):
                        deliverables[name] = full
                        break
    # Collect multi-sample per_sample_outs (e.g. multiplexed 10x Flex sub-samples)
    per_root = os.path.join(archive_dir, "outs", "per_sample_outs")
    if os.path.isdir(per_root):
        sub_dirs = sorted(d for d in os.listdir(per_root) if os.path.isdir(os.path.join(per_root, d)))
        total_cells = 0
        sub_count_with_cells = 0
        for sid in sub_dirs:
            sws = os.path.join(per_root, sid, "web_summary.html")
            if os.path.isfile(sws):
                deliverables[f"web_summary::{sid}"] = sws
                if "web_summary" not in deliverables:
                    deliverables["web_summary"] = sws
            smcsv = os.path.join(per_root, sid, "metrics_summary.csv")
            if os.path.isfile(smcsv) and len(sub_dirs) > 1:
                try:
                    with open(smcsv, "r", encoding="utf-8-sig", newline="") as sf:
                        srows = list(csv.reader(sf))
                    if len(srows) >= 2 and "Metric Name" in srows[0] and "Metric Value" in srows[0]:
                        ni, vi = srows[0].index("Metric Name"), srows[0].index("Metric Value")
                        ci = srows[0].index("Category") if "Category" in srows[0] else -1
                        for r in srows[1:]:
                            if max(ni, vi) < len(r) and r[ni].strip() in ("Cells", "Estimated Number of Cells"):
                                if ci < 0 or (ci < len(r) and r[ci].strip() == "Cells"):
                                    val_str = r[vi].strip()
                                    metrics[f"sub_cells::{sid}"] = val_str
                                    digits = val_str.replace(",", "").strip()
                                    if digits.isdigit():
                                        total_cells += int(digits)
                                        sub_count_with_cells += 1
                                    break
                except Exception:
                    pass
        if len(sub_dirs) > 1 and sub_count_with_cells > 0:
            metrics["Estimated Number of Cells"] = f"{total_cells:,} ({len(sub_dirs)}子样本合计)"
payload = {
    "status": status,
    "exit_code": rc,
    "stage": os.environ.get("STAGE", ""),
    "message": msg,
    "group_key": os.environ["GROUP_KEY"],
    "display_id": os.environ["DISPLAY_ID"],
    "run_id": os.environ["RUN_ID"],
    "pipeline": os.environ["PIPELINE"],
    "host": os.environ["HOST_NAME"],
    "job_id": os.environ.get("JOB_ID", ""),
    "work_dir": os.environ["WORK_DIR"],
    "archive_dir": archive_dir,
    "started_at": os.environ["START_UTC"],
    "finished_at": end_utc,
    "deliverables": deliverables,
    "metrics": metrics,
}
raw = json.dumps(payload, ensure_ascii=False, indent=2) + "\n"
for target in [os.path.join(script_dir, "result.json")] + ([os.path.join(archive_dir, "result.json")] if status == "done" else []):
    tmp = target + ".tmp"
    with open(tmp, "w", encoding="utf-8") as f:
        f.write(raw)
    os.replace(tmp, target)
PY
  else
    cat > "$SCRIPT_DIR/result.json.tmp" <<EOF
{
  "status": "$st",
  "exit_code": $rc,
  "stage": "$STAGE",
  "group_key": "$GROUP_KEY",
  "display_id": "$DISPLAY_ID",
  "run_id": "$RUN_ID",
  "pipeline": "$PIPELINE",
  "host": "$HOST_NAME",
  "work_dir": "$WORK_DIR",
  "archive_dir": "$ARCHIVE_DIR",
  "started_at": "$START_UTC",
  "finished_at": "$end_utc"
}
EOF
    mv -f "$SCRIPT_DIR/result.json.tmp" "$SCRIPT_DIR/result.json"
  fi
}

export GROUP_KEY DISPLAY_ID RUN_ID PIPELINE WORK_DIR SCRIPT_DIR ARCHIVE_DIR OUTPUT_SUBDIR METRICS_CSV_REL START_UTC HOST_NAME STAGE

on_error() {
  local rc=$?
  export STAGE
  write_result "failed" "$rc" "failed at stage=$STAGE rc=$rc" || true
  exit "$rc"
}
trap on_error ERR

mkdir -p "$SCRIPT_DIR"
STAGE='preflight'
export STAGE
`)

	// Verify read-only input directories exist.
	for _, d := range plan.InputDirs {
		fmt.Fprintf(&b, "test -d %s || { echo 'missing input fastq dir: '%s >&2; exit 21; }\n", shellQuote(d), shellQuote(d))
	}
	fmt.Fprintf(&b, "test -x %s || { echo 'missing executable: '%s >&2; exit 22; }\n", shellQuote(plan.ToolPath), shellQuote(plan.ToolPath))
	if plan.ReferencePath != "" {
		fmt.Fprintf(&b, "test -e %s || { echo 'missing reference: '%s >&2; exit 23; }\n", shellQuote(plan.ReferencePath), shellQuote(plan.ReferencePath))
	}
	if plan.VDJReferencePath != "" {
		fmt.Fprintf(&b, "test -e %s || { echo 'missing vdj reference: '%s >&2; exit 24; }\n", shellQuote(plan.VDJReferencePath), shellQuote(plan.VDJReferencePath))
	}

	b.WriteString("\nSTAGE='prepare_workdir'\nexport STAGE\n")
	b.WriteString("rm -rf -- \"$WORK_DIR\"\n")
	b.WriteString("mkdir -p -- \"$WORK_DIR\"\n")
	b.WriteString("cd -- \"$WORK_DIR\"\n")

	// Write auxiliary CSV files in deterministic order if any (multi_config.csv / libraries.csv).
	auxNames := make([]string, 0, len(plan.AuxFiles))
	for name := range plan.AuxFiles {
		auxNames = append(auxNames, name)
	}
	sort.Strings(auxNames)
	for _, name := range auxNames {
		fmt.Fprintf(&b, "printf '%%s' %s > %s\n", shellQuote(plan.AuxFiles[name]), shellQuote(path.Join(plan.WorkDir, name)))
	}

	// Execute bioinformatics command under nice.
	b.WriteString("\nSTAGE='run_pipeline'\nexport STAGE\n")
	quotedArgs := make([]string, 0, len(plan.CommandArgs))
	for _, a := range plan.CommandArgs {
		quotedArgs = append(quotedArgs, shellQuote(a))
	}
	if plan.NiceLevel > 0 {
		fmt.Fprintf(&b, "nice -n %d %s\n", plan.NiceLevel, strings.Join(quotedArgs, " "))
	} else {
		fmt.Fprintf(&b, "%s\n", strings.Join(quotedArgs, " "))
	}

	// Verify deliverables inside WorkDir/<PipelineOutputID>/.
	b.WriteString("\nSTAGE='verify_outputs'\nexport STAGE\n")
	b.WriteString("RUN_OUT_BASE=\"$WORK_DIR/$OUT_ID\"\n")
	for _, rel := range plan.RequiredOutputs {
		fmt.Fprintf(&b, "test -e \"$RUN_OUT_BASE/\"%s || { echo 'missing required output: '%s >&2; exit 31; }\n", shellQuote(rel), shellQuote(rel))
	}

	// Archive only deliverables (outs/ or output/), never SC_RNA_COUNTER_CS/!
	b.WriteString("\nSTAGE='archive'\nexport STAGE\n")
	b.WriteString("ARCHIVE_PARENT=$(dirname -- \"$ARCHIVE_DIR\")\n")
	b.WriteString("ARCHIVE_TMP=\"${ARCHIVE_DIR}.tmp.${JOB_ID:-$$}\"\n")
	b.WriteString("mkdir -p -- \"$ARCHIVE_PARENT\"\n")
	b.WriteString("rm -rf -- \"$ARCHIVE_TMP\"\n")
	b.WriteString("mkdir -p -- \"$ARCHIVE_TMP\"\n")
	b.WriteString("cp -RPp -- \"$RUN_OUT_BASE/$OUTPUT_SUBDIR\" \"$ARCHIVE_TMP/$OUTPUT_SUBDIR\"\n")
	b.WriteString("if [ -e \"$ARCHIVE_DIR\" ]; then\n")
	b.WriteString("  mkdir -p -- \"$ARCHIVE_PARENT/.history\"\n")
	b.WriteString("  mv -- \"$ARCHIVE_DIR\" \"$ARCHIVE_PARENT/.history/$(basename -- \"$ARCHIVE_DIR\")_prev_${RUN_ID}\"\n")
	b.WriteString("fi\n")
	b.WriteString("mv -- \"$ARCHIVE_TMP\" \"$ARCHIVE_DIR\"\n")

	b.WriteString("\nSTAGE='write_result'\nexport STAGE\n")
	b.WriteString("write_result 'done' 0 'ok'\n")

	// Clean up node-local intermediate WorkDir safely after verified archival.
	b.WriteString("\nSTAGE='cleanup'\nexport STAGE\n")
	b.WriteString("if [ \"$CLEANUP_WORK\" -eq 1 ]; then\n")
	b.WriteString("  cd /\n")
	b.WriteString("  case \"$WORK_DIR\" in\n")
	b.WriteString("    ''|'/'|'/share'|'/share1'|'/share/home'|'/share/home/guests04') echo 'refusing unsafe cleanup' >&2; exit 41 ;;\n")
	b.WriteString("  esac\n")
	b.WriteString("  rm -rf -- \"$WORK_DIR\"\n")
	b.WriteString("fi\n")
	b.WriteString("echo \"PHASE_B_DONE run=$RUN_ID archive=$ARCHIVE_DIR\"\n")

	return b.String(), nil
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
