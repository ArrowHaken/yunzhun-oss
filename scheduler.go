package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// AnalysisCfg configures Phase B sample assembly, pipeline routing, and 4-guardrail SGE scheduling.
type AnalysisCfg struct {
	Enabled            bool                  `yaml:"enabled"`
	PauseDispatch      bool                  `yaml:"pause_dispatch,omitempty"`
	StateFile          string                `yaml:"state_file"`
	SummaryFile        string                `yaml:"summary_file"`
	MetadataFile       string                `yaml:"metadata_file,omitempty"`
	ShimoTableFile     string                `yaml:"shimo_table_file,omitempty"`
	OAAPIURL           string                `yaml:"oa_api_url,omitempty"`
	OATokenEnv         string                `yaml:"oa_token_env,omitempty"`
	ExtraManifests     []string              `yaml:"extra_manifests,omitempty"`
	SGEBinDir          string                `yaml:"sge_bin_dir,omitempty"`
	SGEQueue           string                `yaml:"sge_queue,omitempty"`
	SGEUser            string                `yaml:"sge_user,omitempty"`
	SGEPE              string                `yaml:"sge_pe,omitempty"`
	AllowedNodes       []string              `yaml:"allowed_nodes"`
	NodeWorkRoots      map[string]string     `yaml:"node_work_roots"`
	NodeWorkCheckPaths map[string]string     `yaml:"node_work_check_paths,omitempty"`
	ArchiveRoot        string                `yaml:"archive_root"`
	ScriptRoot         string                `yaml:"script_root,omitempty"`
	HomeQuotaRoot      string                `yaml:"home_quota_root,omitempty"`
	MaxConcurrentJobs  int                   `yaml:"max_concurrent_jobs"`
	MaxPerNodeJobs     int                   `yaml:"max_per_node_jobs,omitempty"`
	MaxNodeLoad        float64               `yaml:"max_node_load"`
	MinNodeAvailMemGB  int                   `yaml:"min_node_avail_mem_gb"`
	LocalCores         int                   `yaml:"local_cores"`
	LocalMemGB         int                   `yaml:"local_mem_gb"`
	NiceLevel          int                   `yaml:"nice_level"`
	MinShareFreeGB     int                   `yaml:"min_share_free_gb"`
	MaxHomeUsageGB     int                   `yaml:"max_home_usage_gb"`
	MinWorkFreeGB      int                   `yaml:"min_work_free_gb"`
	DispatchWindow     string                `yaml:"dispatch_window,omitempty"`
	ForceCellsOnGradeB           int                   `yaml:"force_cells_on_grade_b,omitempty"`
	CleanupWorkDir               bool                  `yaml:"cleanup_work_dir"`
	AutoCleanBAMAfterDays        int                   `yaml:"auto_clean_bam_after_days,omitempty"`
	AutoCleanBAMBelowShareFreeGB int                   `yaml:"auto_clean_bam_below_share_free_gb,omitempty"`
	MaxAttempts                  int                   `yaml:"max_attempts"`
	Tools              ToolPathsCfg          `yaml:"tools,omitempty"`
	GenomeRefs         map[string]GenomeRefs `yaml:"genome_refs,omitempty"`
}

func (a *AnalysisCfg) UnmarshalYAML(decode func(any) error) error {
	type plain AnalysisCfg
	v := plain{
		StateFile:         ".state/analysis.json",
		SummaryFile:       ".state/live-summary.json",
		SGEBinDir:         "/opt/gridengine/bin/lx-amd64",
		SGEQueue:          "all.q",
		MaxConcurrentJobs: 1,
		MaxNodeLoad:       40.0,
		MinNodeAvailMemGB: 160,
		LocalCores:        8,
		LocalMemGB:        64,
		NiceLevel:         10,
		MinShareFreeGB:    1024,
		MaxHomeUsageGB:    2800,
		MinWorkFreeGB:     300,
		CleanupWorkDir:    true,
		MaxAttempts:       2,
	}
	if err := decode(&v); err != nil {
		return err
	}
	*a = AnalysisCfg(v)
	return nil
}

func (a *AnalysisCfg) workRootForNode(node string) string {
	if a == nil || a.NodeWorkRoots == nil {
		return ""
	}
	if r, ok := a.NodeWorkRoots[node]; ok && strings.TrimSpace(r) != "" {
		return strings.TrimSpace(r)
	}
	return strings.TrimSpace(a.NodeWorkRoots["default"])
}

// workCheckPathForNode returns the path on the SSH entry host (master01) used to check free
// disk space of the target node's local SSD (e.g. /share1/node-01/guests04 for node01:/share1/guests04/work).
func (a *AnalysisCfg) workCheckPathForNode(node string) string {
	if a != nil && a.NodeWorkCheckPaths != nil {
		if p, ok := a.NodeWorkCheckPaths[node]; ok && strings.TrimSpace(p) != "" {
			return strings.TrimSpace(p)
		}
	}
	return a.workRootForNode(node)
}

func (a *AnalysisCfg) Validate(sshUser string) error {
	if a == nil || !a.Enabled {
		return nil
	}
	if strings.TrimSpace(a.StateFile) == "" {
		return errors.New("analysis.state_file is required")
	}
	if !path.IsAbs(a.ArchiveRoot) || strings.ContainsAny(a.ArchiveRoot, "\r\n\x00") {
		return errors.New("analysis.archive_root must be an absolute POSIX path")
	}
	if a.ScriptRoot != "" && (!path.IsAbs(a.ScriptRoot) || strings.ContainsAny(a.ScriptRoot, "\r\n\x00")) {
		return errors.New("analysis.script_root must be an absolute POSIX path")
	}
	if a.HomeQuotaRoot != "" && (!path.IsAbs(a.HomeQuotaRoot) || strings.ContainsAny(a.HomeQuotaRoot, "\r\n\x00")) {
		return errors.New("analysis.home_quota_root must be an absolute POSIX path")
	}
	if len(a.AllowedNodes) == 0 {
		return errors.New("analysis.allowed_nodes must list at least one node")
	}
	for _, n := range a.AllowedNodes {
		if !safeNodeRe.MatchString(n) {
			return fmt.Errorf("analysis.allowed_nodes has invalid node name %q", n)
		}
		wr := a.workRootForNode(n)
		if !path.IsAbs(wr) || strings.ContainsAny(wr, "\r\n\x00") {
			return fmt.Errorf("analysis.node_work_roots missing absolute path for node %q", n)
		}
		cp := a.workCheckPathForNode(n)
		if !path.IsAbs(cp) || strings.ContainsAny(cp, "\r\n\x00") {
			return fmt.Errorf("analysis.node_work_check_paths has invalid path for node %q", n)
		}
	}
	if a.SGEUser == "" {
		a.SGEUser = sshUser
	}
	if a.MaxConcurrentJobs < 1 || a.MaxConcurrentJobs > 16 {
		return errors.New("analysis.max_concurrent_jobs must be between 1 and 16")
	}
	if a.MaxPerNodeJobs < 0 || a.MaxPerNodeJobs > 16 {
		return errors.New("analysis.max_per_node_jobs must be between 0 and 16")
	}
	if a.LocalCores < 1 || a.LocalCores > 64 || a.LocalMemGB < 4 || a.LocalMemGB > 1024 {
		return errors.New("analysis.local_cores or local_mem_gb out of safe bounds")
	}
	if a.NiceLevel < 0 || a.NiceLevel > 19 {
		return errors.New("analysis.nice_level must be between 0 and 19")
	}
	if a.MaxNodeLoad <= 0 || a.MinNodeAvailMemGB < 0 || a.MinShareFreeGB < 0 || a.MaxHomeUsageGB < 0 || a.MinWorkFreeGB < 0 {
		return errors.New("analysis guardrail thresholds must be non-negative")
	}
	if a.AutoCleanBAMAfterDays < 0 || a.AutoCleanBAMBelowShareFreeGB < 0 {
		return errors.New("analysis auto_clean_bam thresholds must be non-negative")
	}
	if a.MaxAttempts < 1 || a.MaxAttempts > 10 {
		return errors.New("analysis.max_attempts must be between 1 and 10")
	}
	if strings.TrimSpace(a.DispatchWindow) != "" {
		if _, _, _, _, err := parseDispatchWindow(a.DispatchWindow); err != nil {
			return fmt.Errorf("analysis.dispatch_window: %w", err)
		}
	}
	return nil
}

var (
	safeNodeRe   = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	qsubJobIDRe  = regexp.MustCompile(`Your job (\d+)\b`)
	memUnitValue = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?)([KMGTP]?)$`)
)

// NodeHealth captures SGE qhost metrics for a single compute node.
type NodeHealth struct {
	Hostname   string  `json:"hostname"`
	NCPU       int     `json:"ncpu"`
	NTHR       int     `json:"nthr"`
	Load       float64 `json:"load"`
	LoadValid  bool    `json:"load_valid"`
	MemTotalGB float64 `json:"mem_total_gb"`
	MemUsedGB  float64 `json:"mem_used_gb"`
	MemAvailGB float64 `json:"mem_avail_gb"`
}

// SGEJobInfo represents one active row in qstat.
type SGEJobInfo struct {
	JobID string `json:"job_id"`
	Name  string `json:"name"`
	User  string `json:"user"`
	State string `json:"state"`
	Queue string `json:"queue,omitempty"`
}

// ClusterSnapshot captures the live cluster measurements evaluated by the 4 guardrails.
type ClusterSnapshot struct {
	CapturedAt           time.Time              `json:"captured_at"`
	ActiveUserJobs       int                    `json:"active_user_jobs"`
	ActiveUserJobsByNode map[string]int         `json:"active_user_jobs_by_node,omitempty"`
	TotalQueueJobs       int                    `json:"total_queue_jobs"`
	ShareFreeGB     int64                  `json:"share_free_gb"`
	HomeUsageGB     int64                  `json:"home_usage_gb"`
	WorkFreeGB      map[string]int64       `json:"work_free_gb,omitempty"`
	Nodes           map[string]*NodeHealth `json:"nodes,omitempty"`
	DispatchAllowed bool                   `json:"dispatch_allowed"`
	SelectedNode    string                 `json:"selected_node,omitempty"`
	BlockReason     string                 `json:"block_reason,omitempty"`
}

// JobResultFile mirrors the JSON produced by the wrapper script on completion/failure.
type JobResultFile struct {
	Status       string            `json:"status"`
	ExitCode     int               `json:"exit_code"`
	Stage        string            `json:"stage,omitempty"`
	Message      string            `json:"message,omitempty"`
	GroupKey     string            `json:"group_key"`
	DisplayID    string            `json:"display_id"`
	RunID        string            `json:"run_id"`
	Pipeline     string            `json:"pipeline"`
	Host         string            `json:"host,omitempty"`
	JobID        string            `json:"job_id,omitempty"`
	WorkDir      string            `json:"work_dir,omitempty"`
	ArchiveDir   string            `json:"archive_dir,omitempty"`
	StartedAt    string            `json:"started_at,omitempty"`
	FinishedAt   string            `json:"finished_at,omitempty"`
	Deliverables map[string]string `json:"deliverables,omitempty"`
	Metrics      map[string]string `json:"metrics,omitempty"`
}

type AnalysisRunOptions struct {
	DryRun        bool
	IgnoreWindow  bool
	RetryAnalysis bool
	Now           time.Time
	Metadata      MetadataProvider // optional override for tests
}

func parseDispatchWindow(spec string) (int, int, int, int, error) {
	parts := strings.Split(strings.TrimSpace(spec), "-")
	if len(parts) != 2 {
		return 0, 0, 0, 0, errors.New("expected HH:MM-HH:MM")
	}
	parseHM := func(s string) (int, int, error) {
		hm := strings.Split(strings.TrimSpace(s), ":")
		if len(hm) != 2 {
			return 0, 0, fmt.Errorf("invalid time %q", s)
		}
		h, err1 := strconv.Atoi(hm[0])
		m, err2 := strconv.Atoi(hm[1])
		if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
			return 0, 0, fmt.Errorf("invalid time %q", s)
		}
		return h, m, nil
	}
	sh, sm, err := parseHM(parts[0])
	if err != nil {
		return 0, 0, 0, 0, err
	}
	eh, em, err := parseHM(parts[1])
	if err != nil {
		return 0, 0, 0, 0, err
	}
	return sh, sm, eh, em, nil
}

func inDispatchWindow(spec string, now time.Time) (bool, error) {
	if strings.TrimSpace(spec) == "" {
		return true, nil
	}
	sh, sm, eh, em, err := parseDispatchWindow(spec)
	if err != nil {
		return false, err
	}
	cur := now.Hour()*60 + now.Minute()
	start := sh*60 + sm
	end := eh*60 + em
	if start == end {
		return true, nil
	}
	if start < end {
		return cur >= start && cur < end, nil
	}
	// Overnight window, e.g. 22:00-08:00
	return cur >= start || cur < end, nil
}

// parseMemGB converts SGE memory strings (e.g. "1.5T", "621.3G", "1006.4G", "512M") into GiB.
func parseMemGB(raw string) (float64, bool) {
	s := strings.ToUpper(strings.TrimSpace(raw))
	if s == "" || s == "-" {
		return 0, false
	}
	m := memUnitValue.FindStringSubmatch(s)
	if m == nil {
		return 0, false
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, false
	}
	switch m[2] {
	case "T":
		return v * 1024, true
	case "G", "":
		return v, true
	case "M":
		return v / 1024, true
	case "K":
		return v / (1024 * 1024), true
	case "P":
		return v * 1024 * 1024, true
	default:
		return 0, false
	}
}

// parseQhostOutput parses standard SGE `qhost` output into per-node health records.
func parseQhostOutput(out string) map[string]*NodeHealth {
	res := map[string]*NodeHealth{}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 9 {
			continue
		}
		host := fields[0]
		if host == "HOSTNAME" || host == "global" || strings.HasPrefix(host, "---") {
			continue
		}
		nh := &NodeHealth{Hostname: host}
		nh.NCPU, _ = strconv.Atoi(fields[2])
		// Standard 11-column qhost: HOSTNAME ARCH NCPU NSOC NCOR NTHR LOAD MEMTOT MEMUSE SWAPTO SWAPUS
		// Older 9-column qhost: HOSTNAME ARCH NCPU LOAD MEMTOT MEMUSE SWAPTO SWAPUS
		loadIdx, memTotIdx, memUseIdx := 6, 7, 8
		if len(fields) >= 11 {
			nh.NTHR, _ = strconv.Atoi(fields[5])
		} else {
			nh.NTHR = nh.NCPU
			loadIdx, memTotIdx, memUseIdx = 3, 4, 5
		}
		if fields[loadIdx] != "-" {
			if load, err := strconv.ParseFloat(fields[loadIdx], 64); err == nil {
				nh.Load = load
				nh.LoadValid = true
			}
		}
		if tot, ok := parseMemGB(fields[memTotIdx]); ok {
			nh.MemTotalGB = tot
		}
		if used, ok := parseMemGB(fields[memUseIdx]); ok {
			nh.MemUsedGB = used
		}
		if nh.MemTotalGB > 0 {
			avail := nh.MemTotalGB - nh.MemUsedGB
			if avail < 0 {
				avail = 0
			}
			nh.MemAvailGB = math.Round(avail*10) / 10
		}
		res[host] = nh
	}
	return res
}

// parseQstatOutput parses `qstat -u <user>` or `qstat -u '*'`.
func parseQstatOutput(out string) []SGEJobInfo {
	var jobs []SGEJobInfo
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		if _, err := strconv.Atoi(fields[0]); err != nil {
			continue
		}
		job := SGEJobInfo{
			JobID: fields[0],
			Name:  fields[2],
			User:  fields[3],
			State: fields[4],
		}
		if len(fields) >= 8 {
			job.Queue = fields[7]
		}
		jobs = append(jobs, job)
	}
	return jobs
}

func parseFirstInt64Field(s string) (int64, bool) {
	fields := strings.Fields(strings.TrimSpace(s))
	if len(fields) == 0 {
		return 0, false
	}
	raw := strings.TrimRight(fields[0], "GgMmKkTt")
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func sgeEnvPrefix(binDir string) string {
	if strings.TrimSpace(binDir) == "" {
		return ""
	}
	return fmt.Sprintf("export PATH=%s:\"$PATH\"; ", shellQuote(binDir))
}

// EvaluateGuardrails applies all 4 Phase B guardrails and picks the lowest-load eligible node.
func EvaluateGuardrails(cfg *AnalysisCfg, snap *ClusterSnapshot, now time.Time, ignoreWindow bool) (string, string) {
	if cfg == nil || snap == nil {
		return "", "missing analysis config or cluster snapshot"
	}
	if cfg.PauseDispatch {
		return "", "pause_dispatch: SGE qsub dispatch paused by operator"
	}
	if !ignoreWindow && strings.TrimSpace(cfg.DispatchWindow) != "" {
		ok, err := inDispatchWindow(cfg.DispatchWindow, now)
		if err != nil {
			return "", fmt.Sprintf("invalid dispatch_window: %v", err)
		}
		if !ok {
			return "", fmt.Sprintf("outside dispatch_window %s", cfg.DispatchWindow)
		}
	}
	// Guardrail 1: per-user SGE concurrency cap.
	if snap.ActiveUserJobs >= cfg.MaxConcurrentJobs {
		return "", fmt.Sprintf("guardrail[concurrency]: active SGE jobs=%d >= max_concurrent_jobs=%d", snap.ActiveUserJobs, cfg.MaxConcurrentJobs)
	}
	// Guardrail 4 (part A): shared archive disk and user quota guard.
	if cfg.MinShareFreeGB > 0 && snap.ShareFreeGB < int64(cfg.MinShareFreeGB) {
		return "", fmt.Sprintf("guardrail[disk]: /share free=%dG < min_share_free_gb=%dG", snap.ShareFreeGB, cfg.MinShareFreeGB)
	}
	if cfg.MaxHomeUsageGB > 0 && snap.HomeUsageGB >= int64(cfg.MaxHomeUsageGB) {
		return "", fmt.Sprintf("guardrail[quota]: home usage=%dG >= max_home_usage_gb=%dG", snap.HomeUsageGB, cfg.MaxHomeUsageGB)
	}
	// Guardrail 2 + Guardrail 4 (part B): pick lowest-load allowed node meeting load, RAM, and workdir disk thresholds.
	var bestNode string
	bestLoad := math.MaxFloat64
	var rejections []string
	for _, node := range cfg.AllowedNodes {
		nh := snap.Nodes[node]
		if nh == nil {
			rejections = append(rejections, fmt.Sprintf("%s(not in qhost)", node))
			continue
		}
		if !nh.LoadValid {
			rejections = append(rejections, fmt.Sprintf("%s(load unavailable)", node))
			continue
		}
		if cfg.MaxPerNodeJobs > 0 && snap.ActiveUserJobsByNode[node] >= cfg.MaxPerNodeJobs {
			rejections = append(rejections, fmt.Sprintf("%s(user_jobs=%d>=%d)", node, snap.ActiveUserJobsByNode[node], cfg.MaxPerNodeJobs))
			continue
		}
		if nh.Load > cfg.MaxNodeLoad {
			rejections = append(rejections, fmt.Sprintf("%s(load=%.2f>%.2f)", node, nh.Load, cfg.MaxNodeLoad))
			continue
		}
		if cfg.MinNodeAvailMemGB > 0 && nh.MemAvailGB < float64(cfg.MinNodeAvailMemGB) {
			rejections = append(rejections, fmt.Sprintf("%s(avail_mem=%.1fG<%dG)", node, nh.MemAvailGB, cfg.MinNodeAvailMemGB))
			continue
		}
		if cfg.MinWorkFreeGB > 0 {
			wf, ok := snap.WorkFreeGB[node]
			if !ok {
				rejections = append(rejections, fmt.Sprintf("%s(workdir disk unchecked)", node))
				continue
			}
			if wf < int64(cfg.MinWorkFreeGB) {
				rejections = append(rejections, fmt.Sprintf("%s(work_free=%dG<%dG)", node, wf, cfg.MinWorkFreeGB))
				continue
			}
		}
		if nh.Load < bestLoad {
			bestLoad = nh.Load
			bestNode = node
		}
	}
	if bestNode == "" {
		return "", fmt.Sprintf("guardrail[node]: no eligible node (%s)", strings.Join(rejections, "; "))
	}
	return bestNode, ""
}

// CollectClusterSnapshot gathers qhost, qstat, /share df, home du, and per-node workdir df in one SSH call.
func CollectClusterSnapshot(ctx context.Context, remote Remote, cfg *AnalysisCfg) (*ClusterSnapshot, []SGEJobInfo, error) {
	homeRoot := cfg.HomeQuotaRoot
	if homeRoot == "" {
		homeRoot = path.Dir(cfg.ArchiveRoot)
	}
	var b strings.Builder
	b.WriteString("set -u\n")
	b.WriteString(sgeEnvPrefix(cfg.SGEBinDir) + "\n")
	b.WriteString("echo '===QHOST==='\nqhost 2>/dev/null || true\n")
	fmt.Fprintf(&b, "echo '===QSTAT_USER==='\nqstat -u %s 2>/dev/null || true\n", shellQuote(cfg.SGEUser))
	b.WriteString("echo '===QSTAT_ALL==='\nqstat -u '*' 2>/dev/null || true\n")
	b.WriteString("echo '===SHARE_FREE_GB==='\n")
	fmt.Fprintf(&b, "target=%s; while [ ! -e \"$target\" ] && [ \"$target\" != '/' ]; do target=$(dirname -- \"$target\"); done\n", shellQuote(cfg.ArchiveRoot))
	b.WriteString("df -BG -P -- \"$target\" 2>/dev/null | awk 'NR==2{gsub(/G/,\"\",$4); print $4}'\n")
	b.WriteString("echo '===HOME_USAGE_GB==='\n")
	fmt.Fprintf(&b, "if [ -e %s ]; then du -sBG -- %s 2>/dev/null | awk '{gsub(/G/,\"\",$1); print $1}'; else echo 0; fi\n", shellQuote(homeRoot), shellQuote(homeRoot))
	b.WriteString("echo '===WORK_FREE_GB==='\n")
	for _, node := range cfg.AllowedNodes {
		wr := cfg.workCheckPathForNode(node)
		fmt.Fprintf(&b, "w=%s; while [ ! -e \"$w\" ] && [ \"$w\" != '/' ]; do w=$(dirname -- \"$w\"); done\n", shellQuote(wr))
		fmt.Fprintf(&b, "free_g=$(df -BG -P -- \"$w\" 2>/dev/null | awk 'NR==2{gsub(/G/,\"\",$4); print $4}')\n")
		fmt.Fprintf(&b, "printf '%%s %%s\\n' %s \"${free_g:-0}\"\n", shellQuote(node))
	}

	res, err := remote.Run(ctx, b.String(), 60)
	if err != nil {
		return nil, nil, err
	}
	if res.RC != 0 {
		return nil, nil, fmt.Errorf("collect cluster snapshot failed rc=%d stderr=%s", res.RC, strings.TrimSpace(res.Stderr))
	}

	sections := splitMarkedSections(res.Stdout)
	nodes := parseQhostOutput(sections["QHOST"])
	userJobs := parseQstatOutput(sections["QSTAT_USER"])
	allJobs := parseQstatOutput(sections["QSTAT_ALL"])

	shareFree, _ := parseFirstInt64Field(sections["SHARE_FREE_GB"])
	homeUsage, _ := parseFirstInt64Field(sections["HOME_USAGE_GB"])
	workFree := map[string]int64{}
	for _, line := range strings.Split(sections["WORK_FREE_GB"], "\n") {
		f := strings.Fields(line)
		if len(f) == 2 {
			if gb, ok := parseFirstInt64Field(f[1]); ok {
				workFree[f[0]] = gb
			}
		}
	}

	byNode := map[string]int{}
	for _, j := range userJobs {
		if idx := strings.LastIndex(j.Queue, "@"); idx >= 0 && idx+1 < len(j.Queue) {
			host := strings.TrimSpace(j.Queue[idx+1:])
			if host != "" {
				byNode[host]++
			}
		}
	}

	snap := &ClusterSnapshot{
		CapturedAt:           time.Now().UTC(),
		ActiveUserJobs:       len(userJobs),
		ActiveUserJobsByNode: byNode,
		TotalQueueJobs:       len(allJobs),
		ShareFreeGB:          shareFree,
		HomeUsageGB:          homeUsage,
		WorkFreeGB:           workFree,
		Nodes:                nodes,
	}
	return snap, userJobs, nil
}

func splitMarkedSections(out string) map[string]string {
	sections := map[string]string{}
	cur := ""
	var buf []string
	flush := func() {
		if cur != "" {
			sections[cur] = strings.Join(buf, "\n")
		}
		buf = nil
	}
	for _, rawLine := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "===") && strings.HasSuffix(line, "===") && len(line) > 6 {
			flush()
			cur = strings.TrimSuffix(strings.TrimPrefix(line, "==="), "===")
			continue
		}
		buf = append(buf, rawLine)
	}
	flush()
	return sections
}

func buildMetadataProvider(cfg *AnalysisCfg) (MetadataProvider, error) {
	var providers []MetadataProvider
	if strings.TrimSpace(cfg.MetadataFile) != "" {
		lp, err := LoadLocalMetadataProvider(cfg.MetadataFile)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("load analysis.metadata_file: %w", err)
			}
		} else {
			providers = append(providers, lp)
		}
	}
	if strings.TrimSpace(cfg.ShimoTableFile) != "" {
		sp, err := LoadShimoTableMetadataProvider(cfg.ShimoTableFile)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("load analysis.shimo_table_file: %w", err)
			}
		} else {
			providers = append(providers, sp)
		}
	}
	if strings.TrimSpace(cfg.OAAPIURL) != "" {
		token := ""
		if cfg.OATokenEnv != "" {
			token = os.Getenv(cfg.OATokenEnv)
		}
		providers = append(providers, NewYunzhunOAMetadataProvider(cfg.OAAPIURL, token, nil))
	}
	if len(providers) == 0 {
		return nil, nil
	}
	if len(providers) == 1 {
		return providers[0], nil
	}
	return &ChainedMetadataProvider{Providers: providers}, nil
}

// RunAnalysisCycle executes one complete Phase B scheduling & status-sync tick.
func RunAnalysisCycle(ctx context.Context, remote Remote, cfg *Config, dlState *State, opts AnalysisRunOptions) (*LiveSummary, error) {
	if cfg == nil || cfg.Analysis == nil || !cfg.Analysis.Enabled {
		return nil, nil
	}
	acfg := cfg.Analysis
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}

	if !opts.DryRun {
		unlock, err := acquireLock(acfg.StateFile + ".lock")
		if err != nil {
			return nil, err
		}
		defer unlock()
	}

	aState, err := LoadAnalysisState(acfg.StateFile)
	if err != nil {
		return nil, err
	}
	saveAll := func(snap *ClusterSnapshot) (*LiveSummary, error) {
		summary := aState.BuildLiveSummary(snap)
		if opts.DryRun {
			return &summary, nil
		}
		if err := aState.Save(acfg.StateFile); err != nil {
			return &summary, err
		}
		if strings.TrimSpace(acfg.SummaryFile) != "" {
			if err := atomicWriteJSON(acfg.SummaryFile, summary); err != nil {
				return &summary, err
			}
		}
		return &summary, nil
	}

	if opts.RetryAnalysis {
		for _, g := range aState.Groups {
			if (g.Status == analysisFailed || g.Status == analysisBlocked) && !g.ManualIgnored {
				g.Status = analysisWaitingLibs
				g.Attempts = 0
				g.Error = ""
				g.BlockedReason = ""
				g.SGEJobID = ""
				g.RecomputeReadiness()
			}
		}
	}

	// 1. Discover and ingest rename-manifest.json from completed Phase A tasks and extra_manifests.
	manifestPaths := collectManifestPaths(dlState, acfg.ExtraManifests)
	for _, mp := range manifestPaths {
		if _, seen := aState.IngestedManifest[mp]; seen {
			continue
		}
		if remote == nil {
			continue
		}
		raw, err := remote.ReadFile(ctx, mp)
		if err != nil {
			log.Printf("PHASE-B manifest skip %s: %v", mp, err)
			continue
		}
		var manifest RenameManifest
		if err := json.Unmarshal([]byte(raw), &manifest); err != nil {
			log.Printf("PHASE-B invalid manifest %s: %v", mp, err)
			continue
		}
		n, err := aState.IngestManifest(manifest, mp)
		if err != nil {
			log.Printf("PHASE-B ingest error %s: %v", mp, err)
			continue
		}
		log.Printf("PHASE-B ingested manifest %s (%d sample libraries)", mp, n)
	}
	if pruned := aState.DeduplicateGroupLibraries(dlState); pruned > 0 {
		log.Printf("PHASE-B deduplicated redundant same-URI library directories across %d sample groups", pruned)
	}

	// 2. Hydrate metadata for waiting/ready groups.
	metaProvider := opts.Metadata
	if metaProvider == nil {
		metaProvider, err = buildMetadataProvider(acfg)
		if err != nil {
			return nil, err
		}
	}
	if metaProvider != nil {
		for _, g := range aState.Groups {
			if g.ManualIgnored || g.Status == analysisDone || g.Status == analysisSubmitted || g.Status == analysisRunning {
				continue
			}
			rawID, oaID := g.PrimarySampleIDs()
			meta, ok, err := metaProvider.Lookup(ctx, rawID, oaID)
			if err != nil {
				log.Printf("PHASE-B metadata lookup error for %s: %v", g.DisplayID, err)
				continue
			}
			if ok {
				copyM := meta
				g.Metadata = &copyM
				g.RecomputeReadiness()
			}
		}
	}

	// 3. Collect live cluster snapshot and reconcile active SGE jobs.
	var snap *ClusterSnapshot
	var userJobs []SGEJobInfo
	if remote != nil {
		snap, userJobs, err = CollectClusterSnapshot(ctx, remote, acfg)
		if err != nil {
			return saveAll(nil)
		}
		reconcileActiveJobs(ctx, remote, acfg, aState, userJobs)
		if !opts.DryRun {
			autoCleanArchivedBAMs(ctx, remote, acfg, aState, snap, now)
		}
		if snap.ActiveUserJobsByNode == nil {
			snap.ActiveUserJobsByNode = map[string]int{}
		}
		// Account for recently submitted qw jobs not yet showing all.q@<node> in qstat.
		for _, j := range userJobs {
			if strings.Contains(j.Queue, "@") {
				continue
			}
			for _, g := range aState.Groups {
				if g.SGEJobID == j.JobID && g.TargetNode != "" && (g.Status == analysisSubmitted || g.Status == analysisRunning) {
					snap.ActiveUserJobsByNode[g.TargetNode]++
					break
				}
			}
		}
	}

	// 4. Evaluate 4 guardrails and dispatch ready sample groups in deterministic order.
	groupKeys := make([]string, 0, len(aState.Groups))
	for k := range aState.Groups {
		groupKeys = append(groupKeys, k)
	}
	sort.Strings(groupKeys)

	if snap != nil {
		node, reason := EvaluateGuardrails(acfg, snap, now, opts.IgnoreWindow)
		snap.SelectedNode = node
		snap.BlockReason = reason
		snap.DispatchAllowed = node != ""
	}

	var errs []error
	for _, k := range groupKeys {
		g := aState.Groups[k]
		if g.ManualIgnored || g.Status != analysisReady {
			continue
		}
		if g.Attempts >= acfg.MaxAttempts {
			g.Status = analysisBlocked
			g.BlockedReason = fmt.Sprintf("reached max_attempts=%d: %s", acfg.MaxAttempts, g.Error)
			continue
		}
		if snap == nil {
			log.Printf("PHASE-B DRY-RUN ready group=%s display=%s (no remote snapshot)", g.GroupKey, g.DisplayID)
			continue
		}
		targetNode, blockReason := EvaluateGuardrails(acfg, snap, now, opts.IgnoreWindow)
		snap.SelectedNode = targetNode
		snap.BlockReason = blockReason
		snap.DispatchAllowed = targetNode != ""
		if targetNode == "" {
			log.Printf("PHASE-B dispatch paused for %s: %s", g.DisplayID, blockReason)
			break
		}

		attemptSuffix, err := attemptID()
		if err != nil {
			errs = append(errs, err)
			continue
		}
		runID := fmt.Sprintf("%s_%s_%s", sanitizeRunID(g.DisplayID), now.UTC().Format("20060102T150405"), attemptSuffix[:6])
		plan, err := BuildPipelinePlan(g, acfg, targetNode, runID)
		if err != nil {
			g.Status = analysisBlocked
			g.BlockedReason = err.Error()
			g.Error = err.Error()
			g.UpdatedAt = time.Now().UTC()
			log.Printf("PHASE-B group %s blocked during routing: %v", g.DisplayID, err)
			continue
		}

		if opts.DryRun {
			log.Printf("PHASE-B DRY-RUN would submit group=%s display=%s pipeline=%s node=%s cores=%d mem=%dG work=%s archive=%s",
				g.GroupKey, g.DisplayID, plan.Pipeline, plan.TargetNode, plan.LocalCores, plan.LocalMemGB, plan.WorkDir, plan.ArchiveDir)
			reserveSubmittedNodeCapacity(snap, targetNode, plan.LocalCores, plan.LocalMemGB)
			continue
		}

		scriptContent, err := RenderWrapperScript(plan)
		if err != nil {
			g.Status = analysisBlocked
			g.BlockedReason = err.Error()
			g.Error = err.Error()
			continue
		}

		jobID, err := submitSGEPlan(ctx, remote, acfg, plan, scriptContent)
		if err != nil {
			g.Attempts++
			g.Error = err.Error()
			if g.Attempts >= acfg.MaxAttempts {
				g.Status = analysisFailed
			}
			g.UpdatedAt = time.Now().UTC()
			errs = append(errs, fmt.Errorf("submit %s: %w", g.DisplayID, err))
			log.Printf("PHASE-B submit failed for %s: %v", g.DisplayID, err)
			continue
		}

		g.Status = analysisSubmitted
		g.Pipeline = plan.Pipeline
		g.ToolPath = plan.ToolPath
		g.ReferencePath = plan.ReferencePath
		g.RunID = plan.RunID
		g.SGEJobID = jobID
		g.TargetNode = plan.TargetNode
		g.WorkDir = plan.WorkDir
		g.ScriptDir = plan.ScriptDir
		g.ArchiveDir = plan.ArchiveDir
		g.ResultJSONPath = path.Join(plan.ScriptDir, "result.json")
		g.Attempts++
		g.Error = ""
		g.BlockedReason = ""
		g.SubmittedAt = time.Now().UTC()
		g.UpdatedAt = g.SubmittedAt
		reserveSubmittedNodeCapacity(snap, targetNode, plan.LocalCores, plan.LocalMemGB)
		log.Printf("PHASE-B submitted group=%s display=%s job_id=%s pipeline=%s node=%s cores=%d mem=%dG",
			g.GroupKey, g.DisplayID, jobID, plan.Pipeline, plan.TargetNode, plan.LocalCores, plan.LocalMemGB)
	}

	summary, saveErr := saveAll(snap)
	if saveErr != nil {
		errs = append(errs, saveErr)
	}
	return summary, errors.Join(errs...)
}

func reserveSubmittedNodeCapacity(snap *ClusterSnapshot, node string, cores, memGB int) {
	if snap == nil {
		return
	}
	snap.ActiveUserJobs++
	if snap.ActiveUserJobsByNode == nil {
		snap.ActiveUserJobsByNode = map[string]int{}
	}
	if node != "" {
		snap.ActiveUserJobsByNode[node]++
		if nh := snap.Nodes[node]; nh != nil {
			nh.Load += float64(cores)
			if nh.MemAvailGB >= float64(memGB) {
				nh.MemAvailGB -= float64(memGB)
			} else {
				nh.MemAvailGB = 0
			}
		}
		if snap.WorkFreeGB != nil && snap.WorkFreeGB[node] > 250 {
			snap.WorkFreeGB[node] -= 250
		}
	}
}

func collectManifestPaths(dlState *State, extra []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	if dlState != nil {
		ids := make([]string, 0, len(dlState.Tasks))
		for id := range dlState.Tasks {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			t := dlState.Tasks[id]
			if t == nil || t.Status != taskDone || t.ManualIgnored {
				continue
			}
			if t.StandardizedDir != "" {
				add(path.Join(t.StandardizedDir, "rename-manifest.json"))
			} else if t.OutputDir != "" {
				add(path.Join(t.OutputDir, "standardized", "rename-manifest.json"))
			}
		}
	}
	for _, p := range extra {
		add(p)
	}
	return out
}

func submitSGEPlan(ctx context.Context, remote Remote, cfg *AnalysisCfg, plan *PipelinePlan, scriptContent string) (string, error) {
	mkCmd := "mkdir -p -- " + shellQuote(plan.ScriptDir)
	res, err := remote.Run(ctx, mkCmd, 30)
	if err != nil {
		return "", err
	}
	if res.RC != 0 {
		return "", fmt.Errorf("mkdir script_dir rc=%d %s", res.RC, strings.TrimSpace(res.Stderr))
	}
	scriptPath := path.Join(plan.ScriptDir, "run.sh")
	if err := remote.WriteFile(ctx, scriptPath, scriptContent); err != nil {
		return "", err
	}

	var qsubArgs []string
	qsubArgs = append(qsubArgs, "qsub")
	if strings.TrimSpace(cfg.SGEQueue) != "" {
		qsubArgs = append(qsubArgs, "-q", shellQuote(cfg.SGEQueue))
	}
	qsubArgs = append(qsubArgs, "-l", shellQuote("hostname="+plan.TargetNode))
	if strings.TrimSpace(cfg.SGEPE) != "" {
		qsubArgs = append(qsubArgs, "-pe", shellQuote(cfg.SGEPE), strconv.Itoa(plan.LocalCores))
	}
	qsubArgs = append(qsubArgs, shellQuote(scriptPath))

	cmd := fmt.Sprintf("chmod 700 -- %s && %s%s", shellQuote(scriptPath), sgeEnvPrefix(cfg.SGEBinDir), strings.Join(qsubArgs, " "))
	res, err = remote.Run(ctx, cmd, 60)
	if err != nil {
		return "", err
	}
	if res.RC != 0 {
		return "", fmt.Errorf("qsub failed rc=%d stdout=%s stderr=%s", res.RC, strings.TrimSpace(res.Stdout), strings.TrimSpace(res.Stderr))
	}
	m := qsubJobIDRe.FindStringSubmatch(res.Stdout)
	if m == nil {
		return "", fmt.Errorf("unexpected qsub output: %q", strings.TrimSpace(res.Stdout))
	}
	return m[1], nil
}

func reconcileActiveJobs(ctx context.Context, remote Remote, cfg *AnalysisCfg, aState *AnalysisState, userJobs []SGEJobInfo) {
	live := map[string]SGEJobInfo{}
	for _, j := range userJobs {
		live[j.JobID] = j
	}
	for _, g := range aState.Groups {
		if g.Status != analysisSubmitted && g.Status != analysisRunning {
			continue
		}
		// 1. Check authoritative result.json first.
		if g.ResultJSONPath != "" {
			if raw, err := remote.ReadFile(ctx, g.ResultJSONPath); err == nil && strings.TrimSpace(raw) != "" {
				var rf JobResultFile
				if jErr := json.Unmarshal([]byte(raw), &rf); jErr == nil {
					g.Deliverables = rf.Deliverables
					g.Metrics = rf.Metrics
					g.UpdatedAt = time.Now().UTC()
					if t, err := time.Parse(time.RFC3339, rf.FinishedAt); err == nil {
						g.FinishedAt = t
					} else {
						g.FinishedAt = g.UpdatedAt
					}
					if rf.Status == "done" && rf.ExitCode == 0 {
						g.Status = analysisDone
						g.BAMCleanedAt = time.Time{}
						g.Error = ""
						g.BlockedReason = ""
						log.Printf("PHASE-B job completed group=%s job_id=%s archive=%s", g.DisplayID, g.SGEJobID, g.ArchiveDir)
					} else {
						g.Status = analysisFailed
						g.Error = fmt.Sprintf("stage=%s exit=%d %s", rf.Stage, rf.ExitCode, rf.Message)
						log.Printf("PHASE-B job failed group=%s job_id=%s err=%s", g.DisplayID, g.SGEJobID, g.Error)
					}
					continue
				}
			}
		}

		// 2. Otherwise inspect live SGE queue state.
		if j, ok := live[g.SGEJobID]; ok {
			g.UpdatedAt = time.Now().UTC()
			if strings.Contains(j.State, "E") {
				reason := fetchSGEErrorReason(ctx, remote, cfg.SGEBinDir, g.SGEJobID)
				g.Status = analysisBlocked
				g.BlockedReason = fmt.Sprintf("SGE job %s entered %s: %s", g.SGEJobID, j.State, reason)
				g.Error = g.BlockedReason
				log.Printf("PHASE-B job error-state group=%s: %s", g.DisplayID, g.BlockedReason)
				continue
			}
			if strings.Contains(j.State, "r") {
				g.Status = analysisRunning
			}
			continue
		}

		// 3. Job vanished from qstat without writing result.json (e.g. qdel or OOM kill).
		g.Status = analysisFailed
		g.Error = fmt.Sprintf("SGE job %s exited without result.json (check %s/sge.log)", g.SGEJobID, g.ScriptDir)
		g.UpdatedAt = time.Now().UTC()
	}
}

func fetchSGEErrorReason(ctx context.Context, remote Remote, sgeBinDir, jobID string) string {
	cmd := fmt.Sprintf("%sqstat -j %s 2>/dev/null | grep -i 'error reason' | head -n 3", sgeEnvPrefix(sgeBinDir), shellQuote(jobID))
	res, err := remote.Run(ctx, cmd, 20)
	if err != nil || strings.TrimSpace(res.Stdout) == "" {
		return "unknown SGE error state"
	}
	return strings.TrimSpace(res.Stdout)
}

func isSafeChildArchiveDir(archiveRoot, targetDir string) (string, bool) {
	root := path.Clean(strings.TrimSpace(archiveRoot))
	target := path.Clean(strings.TrimSpace(targetDir))
	if !path.IsAbs(root) || !path.IsAbs(target) || root == "/" || target == root {
		return "", false
	}
	if strings.ContainsAny(target, "\r\n\x00") || strings.Contains(target, ".staging") || strings.Contains(target, ".tmp") {
		return "", false
	}
	if !strings.HasPrefix(target, root+"/") {
		return "", false
	}
	return target, true
}

// autoCleanArchivedBAMs prunes bulky *.bam and *.bam.bai files inside already-completed (done)
// sample archive directories when either:
//  1. FinishedAt is older than acfg.AutoCleanBAMAfterDays (when > 0), OR
//  2. Live /share free space drops below acfg.AutoCleanBAMBelowShareFreeGB (when > 0), oldest archives first.
//
// Active/staging directories, raw FASTQs, and core deliverables (matrices, web_summary.html, cloupe, VDJ/ATAC outputs) are never touched.
func autoCleanArchivedBAMs(ctx context.Context, remote Remote, acfg *AnalysisCfg, aState *AnalysisState, snap *ClusterSnapshot, now time.Time) {
	if acfg == nil || remote == nil || aState == nil {
		return
	}
	if acfg.AutoCleanBAMAfterDays <= 0 && acfg.AutoCleanBAMBelowShareFreeGB <= 0 {
		return
	}

	var candidates []*SampleGroupRecord
	for _, g := range aState.Groups {
		if g == nil || g.Status != analysisDone || !g.BAMCleanedAt.IsZero() {
			continue
		}
		if _, ok := isSafeChildArchiveDir(acfg.ArchiveRoot, g.ArchiveDir); !ok {
			continue
		}
		candidates = append(candidates, g)
	}
	if len(candidates) == 0 {
		return
	}

	sort.Slice(candidates, func(i, j int) bool {
		fi, fj := candidates[i].FinishedAt, candidates[j].FinishedAt
		if !fi.Equal(fj) {
			return fi.Before(fj)
		}
		return candidates[i].GroupKey < candidates[j].GroupKey
	})

	for _, g := range candidates {
		ageDue := acfg.AutoCleanBAMAfterDays > 0 && !g.FinishedAt.IsZero() &&
			now.Sub(g.FinishedAt) >= time.Duration(acfg.AutoCleanBAMAfterDays)*24*time.Hour
		spaceDue := acfg.AutoCleanBAMBelowShareFreeGB > 0 && snap != nil &&
			snap.ShareFreeGB > 0 && snap.ShareFreeGB < int64(acfg.AutoCleanBAMBelowShareFreeGB)
		if !ageDue && !spaceDue {
			continue
		}

		cleanDir, ok := isSafeChildArchiveDir(acfg.ArchiveRoot, g.ArchiveDir)
		if !ok {
			continue
		}
		qDir := shellQuote(cleanDir)
		cmd := fmt.Sprintf(
			"if [ -d %s ]; then b=$(find %s -type f \\( -name '*.bam' -o -name '*.bam.bai' \\) -printf '%%s\\n' 2>/dev/null | awk '{s+=$1} END {print s+0}'); find %s -type f \\( -name '*.bam' -o -name '*.bam.bai' \\) -delete && printf '%%s\\n' \"$b\"; else echo 0; fi",
			qDir, qDir, qDir,
		)
		res, err := remote.Run(ctx, cmd, 180)
		if err != nil || res == nil || res.RC != 0 {
			log.Printf("PHASE-B auto-clean BAM skipped for %s (%s): err=%v", g.DisplayID, cleanDir, err)
			continue
		}

		var freedBytes int64
		for _, ln := range strings.Split(strings.TrimSpace(res.Stdout), "\n") {
			if v, pErr := strconv.ParseInt(strings.TrimSpace(ln), 10, 64); pErr == nil {
				freedBytes = v
			}
		}
		g.BAMCleanedAt = now.UTC()
		if g.Deliverables != nil {
			delete(g.Deliverables, "bam")
		}
		freedGB := float64(freedBytes) / (1024 * 1024 * 1024)
		if snap != nil && freedBytes > 0 {
			deltaGB := freedBytes / (1024 * 1024 * 1024)
			if deltaGB < 1 {
				deltaGB = 1
			}
			snap.ShareFreeGB += deltaGB
			if snap.HomeUsageGB > deltaGB {
				snap.HomeUsageGB -= deltaGB
			}
		}
		reasonTag := "age_expired"
		if !ageDue && spaceDue {
			reasonTag = "low_share_free"
		}
		log.Printf("PHASE-B auto-cleaned archived BAMs group=%s reason=%s freed=%.2fGB dir=%s", g.DisplayID, reasonTag, freedGB, cleanDir)
	}
}
