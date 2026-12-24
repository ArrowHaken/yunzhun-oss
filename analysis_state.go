package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const analysisStateVersion = 1

const (
	analysisWaitingLibs = "waiting_libraries"
	analysisWaitingMeta = "waiting_metadata"
	analysisReady       = "ready"
	analysisSubmitted   = "submitted"
	analysisRunning     = "running"
	analysisDone        = "done"
	analysisFailed      = "failed"
	analysisBlocked     = "blocked"
)

// LibraryDelivery tracks verified standardized FASTQ directories for one library role
// within a biological sample group (supports multiple delivery batches/supplements).
type LibraryDelivery struct {
	SampleID       string    `json:"sample_id"`
	OANormalizedID string    `json:"oa_normalized_id,omitempty"`
	Prefix         string    `json:"prefix,omitempty"`
	Role           string    `json:"role"`
	Platform       string    `json:"platform"`
	KitCategory    string    `json:"kit_category,omitempty"`
	FastqDirs      []string  `json:"fastq_dirs"`
	R1Files        []string  `json:"r1_files,omitempty"`
	R2Files        []string  `json:"r2_files,omitempty"`
	TaskIDs        []string  `json:"task_ids,omitempty"`
	Vendors        []string  `json:"vendors,omitempty"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// SampleGroupRecord is the persistent Phase B unit of standard bioinfo execution.
// Multiple sibling libraries (e.g. CMGI+OMGI, CFX+TFX+BFX, MA18A+MA18G) converge into one group.
type SampleGroupRecord struct {
	GroupKey       string                      `json:"group_key"`
	DisplayID      string                      `json:"display_id"`
	Platform       string                      `json:"platform"`
	KitCategory    string                      `json:"kit_category,omitempty"`
	IsGEMX         bool                        `json:"is_gemx"`
	HasUnknownCode bool                        `json:"has_unknown_code,omitempty"`
	SourceTaskIDs  []string                    `json:"source_task_ids,omitempty"`
	Libraries      map[string]*LibraryDelivery `json:"libraries"` // role -> delivery
	RequiredRoles  []string                    `json:"required_roles"`
	MissingRoles   []string                    `json:"missing_roles,omitempty"`
	Metadata       *SampleMetadata             `json:"metadata,omitempty"`
	ManualIgnored  bool                        `json:"manual_ignored,omitempty"`
	Status         string                      `json:"status"`
	BlockedReason  string                      `json:"blocked_reason,omitempty"`
	Error          string                      `json:"error,omitempty"`
	Pipeline       string                      `json:"pipeline,omitempty"`
	ToolPath       string                      `json:"tool_path,omitempty"`
	ReferencePath  string                      `json:"reference_path,omitempty"`
	RunID          string                      `json:"run_id,omitempty"`
	SGEJobID       string                      `json:"sge_job_id,omitempty"`
	TargetNode     string                      `json:"target_node,omitempty"`
	WorkDir        string                      `json:"work_dir,omitempty"`
	ScriptDir      string                      `json:"script_dir,omitempty"`
	ArchiveDir     string                      `json:"archive_dir,omitempty"`
	ResultJSONPath string                      `json:"result_json_path,omitempty"`
	Deliverables   map[string]string           `json:"deliverables,omitempty"`
	Metrics        map[string]string           `json:"metrics,omitempty"`
	Attempts       int                         `json:"attempts"`
	SubmittedAt    time.Time                   `json:"submitted_at,omitempty"`
	FinishedAt     time.Time                   `json:"finished_at,omitempty"`
	BAMCleanedAt   time.Time                   `json:"bam_cleaned_at,omitempty"`
	UpdatedAt      time.Time                   `json:"updated_at"`
}

// AnalysisState persists Phase B sample assembly and SGE execution state separately from Phase A.
type AnalysisState struct {
	Version          int                           `json:"version"`
	IngestedManifest map[string]time.Time          `json:"ingested_manifests"`
	Groups           map[string]*SampleGroupRecord `json:"groups"`
	UpdatedAt        time.Time                     `json:"updated_at"`
}

func newAnalysisState() *AnalysisState {
	return &AnalysisState{
		Version:          analysisStateVersion,
		IngestedManifest: map[string]time.Time{},
		Groups:           map[string]*SampleGroupRecord{},
	}
}

func LoadAnalysisState(filename string) (*AnalysisState, error) {
	b, err := os.ReadFile(filename)
	if errors.Is(err, os.ErrNotExist) {
		return newAnalysisState(), nil
	}
	if err != nil {
		return nil, err
	}
	var s AnalysisState
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("corrupt analysis state %s: %w", filename, err)
	}
	if s.Version != analysisStateVersion {
		return nil, fmt.Errorf("unsupported analysis state version %d", s.Version)
	}
	if s.IngestedManifest == nil {
		s.IngestedManifest = map[string]time.Time{}
	}
	if s.Groups == nil {
		s.Groups = map[string]*SampleGroupRecord{}
	}
	for k, g := range s.Groups {
		if g == nil || g.GroupKey == "" {
			return nil, fmt.Errorf("invalid analysis group %q", k)
		}
		if g.Libraries == nil {
			g.Libraries = map[string]*LibraryDelivery{}
		}
	}
	return &s, nil
}

func (s *AnalysisState) Save(filename string) error {
	s.UpdatedAt = time.Now().UTC()
	return atomicWriteJSON(filename, s)
}

func atomicWriteJSON(filename string, v any) error {
	if err := os.MkdirAll(filepath.Dir(filename), 0700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(filename), ".state-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	defer f.Close()
	if _, err = f.Write(b); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmp, filename); err != nil {
		return err
	}
	return syncDir(filepath.Dir(filename))
}

// IngestManifest merges a Phase A rename-manifest.json into sample groups.
// Calling it repeatedly with the same manifestPath is idempotent.
func (s *AnalysisState) IngestManifest(manifest RenameManifest, manifestPath string) (int, error) {
	if manifestPath != "" {
		if _, seen := s.IngestedManifest[manifestPath]; seen {
			return 0, nil
		}
	}
	if len(manifest.Entries) == 0 {
		if manifestPath != "" {
			s.IngestedManifest[manifestPath] = time.Now().UTC()
		}
		return 0, nil
	}

	// Group entries by SampleID within this manifest.
	type sampleBucket struct {
		sampleID string
		entries  []RenameEntry
	}
	buckets := map[string]*sampleBucket{}
	var sampleOrder []string
	for _, e := range manifest.Entries {
		if strings.TrimSpace(e.SampleID) == "" {
			continue
		}
		b, ok := buckets[e.SampleID]
		if !ok {
			b = &sampleBucket{sampleID: e.SampleID}
			buckets[e.SampleID] = b
			sampleOrder = append(sampleOrder, e.SampleID)
		}
		b.entries = append(b.entries, e)
	}
	sort.Strings(sampleOrder)

	now := time.Now().UTC()
	touched := 0
	for _, sampleID := range sampleOrder {
		b := buckets[sampleID]
		info, parsed := ParseSampleCode(sampleID)
		if !parsed {
			// Fallback for non-standard/smoke-test sample names (e.g. tinygex).
			first := b.entries[0]
			role := first.LibraryRole
			if role == "" {
				role = "gex"
			}
			platform := first.Platform
			if platform == "" {
				platform = "10x"
			}
			info = SampleCodeInfo{
				RawID:          sampleID,
				OANormalizedID: first.OANormalizedID,
				KitCategory:    first.KitCategory,
				LibraryRole:    role,
				Platform:       platform,
			}
			if info.OANormalizedID == "" {
				info.OANormalizedID = sampleID
			}
		}

		groupKey := info.SampleGroupKey()
		group, exists := s.Groups[groupKey]
		if !exists {
			group = &SampleGroupRecord{
				GroupKey:       groupKey,
				DisplayID:      sampleID,
				Platform:       info.Platform,
				KitCategory:    info.KitCategory,
				IsGEMX:         info.IsGEMX(),
				HasUnknownCode: !parsed,
				Libraries:      map[string]*LibraryDelivery{},
				Status:         analysisWaitingLibs,
				UpdatedAt:      now,
			}
			s.Groups[groupKey] = group
		}
		if !parsed {
			group.HasUnknownCode = true
		}
		if manifest.TaskID != "" {
			appendUniqueString(&group.SourceTaskIDs, manifest.TaskID)
		}
		if info.IsGEMX() {
			group.IsGEMX = true
		}
		// Prefer GEX / cDNA / ATAC primary ID as DisplayID for clean output directory names.
		if info.LibraryRole == "gex" || info.LibraryRole == "huada_cdna" || info.LibraryRole == "atac" {
			group.DisplayID = sampleID
		}
		if group.KitCategory == "" && info.KitCategory != "" {
			group.KitCategory = info.KitCategory
		}

		lib, ok := group.Libraries[info.LibraryRole]
		if !ok {
			lib = &LibraryDelivery{
				SampleID:       sampleID,
				OANormalizedID: info.OANormalizedID,
				Prefix:         info.Prefix,
				Role:           info.LibraryRole,
				Platform:       info.Platform,
				KitCategory:    info.KitCategory,
			}
			group.Libraries[info.LibraryRole] = lib
		}
		fastqDir := path.Join(manifest.DeliveryDir, "standardized", sampleID)
		dirAdded := appendUniqueString(&lib.FastqDirs, fastqDir)
		for _, e := range b.entries {
			absPath := path.Join(manifest.DeliveryDir, e.StandardRelPath)
			switch strings.ToUpper(e.Read) {
			case "R1":
				appendUniqueString(&lib.R1Files, absPath)
			case "R2":
				appendUniqueString(&lib.R2Files, absPath)
			}
		}
		sort.Strings(lib.R1Files)
		sort.Strings(lib.R2Files)
		if manifest.TaskID != "" {
			appendUniqueString(&lib.TaskIDs, manifest.TaskID)
		}
		if manifest.Vendor != "" {
			appendUniqueString(&lib.Vendors, manifest.Vendor)
		}
		lib.UpdatedAt = now
		group.UpdatedAt = now

		// If new supplemental FASTQ arrived for an already-completed group, re-open for re-evaluation.
		if dirAdded && group.Status == analysisDone {
			group.Status = analysisWaitingLibs
			group.Error = ""
			group.BlockedReason = ""
			group.BAMCleanedAt = time.Time{}
		}
		group.RecomputeReadiness()
		touched++
	}

	if manifestPath != "" {
		s.IngestedManifest[manifestPath] = now
	}
	return touched, nil
}

// DeduplicateGroupLibraries prunes duplicate FastqDirs/R1Files/R2Files from sample groups when
// multiple Phase A tasks downloaded the exact same (vendor, address) delivery URI (or when a
// duplicate task was marked manual_ignored), preventing Cell Ranger 'duplicate FASTQs found' failures.
func (s *AnalysisState) DeduplicateGroupLibraries(dlState *State) int {
	if s == nil || dlState == nil || len(dlState.Tasks) == 0 {
		return 0
	}

	// 1. Identify redundant duplicate tasks sharing the exact same (vendor, address) and sample set,
	// or tasks explicitly marked manual_ignored while another active task covers the same library.
	type addrKey struct {
		vendor  string
		address string
	}
	byAddr := map[addrKey][]*Task{}
	for _, t := range dlState.Tasks {
		if t == nil || t.Vendor == "" || t.Address == "" {
			continue
		}
		if t.OutputDir == "" && t.StandardizedDir == "" {
			continue
		}
		k := addrKey{vendor: t.Vendor, address: strings.TrimRight(strings.TrimSpace(t.Address), "/")}
		byAddr[k] = append(byAddr[k], t)
	}

	redundantTasks := map[string]bool{}
	redundantPrefixes := []string{}
	addRedundant := func(t *Task) {
		if t == nil || redundantTasks[t.ID] {
			return
		}
		redundantTasks[t.ID] = true
		if p := strings.TrimRight(strings.TrimSpace(t.StandardizedDir), "/"); p != "" {
			redundantPrefixes = append(redundantPrefixes, p+"/")
		}
		if p := strings.TrimRight(strings.TrimSpace(t.OutputDir), "/"); p != "" {
			redundantPrefixes = append(redundantPrefixes, p+"/")
		}
	}

	for _, list := range byAddr {
		if len(list) <= 1 {
			if len(list) == 1 && list[0].ManualIgnored {
				addRedundant(list[0])
			}
			continue
		}
		// Sort non-ignored first, then non-supplement (original base ID) first, then earliest UpdatedAt.
		sort.Slice(list, func(i, j int) bool {
			a, b := list[i], list[j]
			if a.ManualIgnored != b.ManualIgnored {
				return !a.ManualIgnored
			}
			if (a.BatchKey == "") != (b.BatchKey == "") {
				return a.BatchKey == ""
			}
			if !a.UpdatedAt.Equal(b.UpdatedAt) {
				return a.UpdatedAt.Before(b.UpdatedAt)
			}
			return a.ID < b.ID
		})
		primary := list[0]
		if primary.ManualIgnored {
			for _, t := range list {
				addRedundant(t)
			}
			continue
		}
		primarySamples := map[string]bool{}
		for _, sc := range primary.Samples {
			if id := strings.ToUpper(strings.TrimSpace(sc.RawID)); id != "" {
				primarySamples[id] = true
			}
		}
		for _, dup := range list[1:] {
			if dup.ManualIgnored {
				addRedundant(dup)
				continue
			}
			// Mark as redundant if dup adds zero new sample IDs beyond primary.
			addsNew := false
			if len(primarySamples) == 0 && len(dup.Samples) > 0 {
				addsNew = true
			}
			for _, sc := range dup.Samples {
				id := strings.ToUpper(strings.TrimSpace(sc.RawID))
				if id != "" && !primarySamples[id] {
					addsNew = true
					break
				}
			}
			if !addsNew {
				addRedundant(dup)
			}
		}
	}

	if len(redundantTasks) == 0 {
		return 0
	}

	isRedundantPath := func(p string) bool {
		clean := strings.TrimSpace(p)
		for _, pref := range redundantPrefixes {
			if strings.HasPrefix(clean+"/", pref) || strings.HasPrefix(clean, pref) {
				return true
			}
		}
		return false
	}

	prunedGroups := 0
	for _, g := range s.Groups {
		if g == nil {
			continue
		}
		changed := false
		for _, lib := range g.Libraries {
			if lib == nil || len(lib.FastqDirs) <= 1 {
				continue
			}
			var keptDirs []string
			for _, d := range lib.FastqDirs {
				if !isRedundantPath(d) {
					keptDirs = append(keptDirs, d)
				}
			}
			// Never empty out a library completely; only prune when canonical FastqDir(s) remain.
			if len(keptDirs) == 0 || len(keptDirs) == len(lib.FastqDirs) {
				continue
			}
			lib.FastqDirs = keptDirs
			if len(lib.R1Files) > 0 {
				var keptR1 []string
				for _, f := range lib.R1Files {
					if !isRedundantPath(f) {
						keptR1 = append(keptR1, f)
					}
				}
				if len(keptR1) > 0 {
					lib.R1Files = keptR1
				}
			}
			if len(lib.R2Files) > 0 {
				var keptR2 []string
				for _, f := range lib.R2Files {
					if !isRedundantPath(f) {
						keptR2 = append(keptR2, f)
					}
				}
				if len(keptR2) > 0 {
					lib.R2Files = keptR2
				}
			}
			if len(lib.TaskIDs) > 1 {
				var keptTIDs []string
				for _, tid := range lib.TaskIDs {
					if !redundantTasks[tid] {
						keptTIDs = append(keptTIDs, tid)
					}
				}
				if len(keptTIDs) > 0 {
					lib.TaskIDs = keptTIDs
				}
			}
			changed = true
		}
		if len(g.SourceTaskIDs) > 1 {
			var keptSrc []string
			for _, tid := range g.SourceTaskIDs {
				if !redundantTasks[tid] {
					keptSrc = append(keptSrc, tid)
				}
			}
			if len(keptSrc) > 0 && len(keptSrc) != len(g.SourceTaskIDs) {
				g.SourceTaskIDs = keptSrc
				changed = true
			}
		}
		if changed {
			g.UpdatedAt = time.Now().UTC()
			prunedGroups++
		}
	}
	return prunedGroups
}

// RecomputeReadiness updates RequiredRoles, MissingRoles, and transitions non-terminal groups
// among waiting_libraries -> waiting_metadata -> ready.
func (g *SampleGroupRecord) RecomputeReadiness() {
	reqSet := map[string]bool{}
	for role, lib := range g.Libraries {
		reqSet[role] = true
		if info, ok := ParseSampleCode(lib.SampleID); ok && info.PairedRole != "" {
			reqSet[info.PairedRole] = true
		}
		switch role {
		case "huada_cdna":
			reqSet["huada_oligo"] = true
		case "huada_oligo":
			reqSet["huada_cdna"] = true
		case "multiome_atac":
			reqSet["multiome_gex"] = true
		case "multiome_gex":
			reqSet["multiome_atac"] = true
		case "tcr", "bcr", "protein", "crispr":
			reqSet["gex"] = true
		}
	}
	if g.Metadata != nil {
		for _, r := range g.Metadata.ExpectedRoles {
			r = strings.TrimSpace(r)
			if r != "" {
				reqSet[r] = true
			}
		}
	}
	req := make([]string, 0, len(reqSet))
	for r := range reqSet {
		req = append(req, r)
	}
	sort.Strings(req)
	g.RequiredRoles = req

	var missing []string
	for _, r := range req {
		lib := g.Libraries[r]
		if lib == nil && r == "flex" {
			lib = g.Libraries["gex"]
		}
		if lib == nil || len(lib.FastqDirs) == 0 {
			missing = append(missing, r)
		}
	}
	g.MissingRoles = missing
	if g.ManualIgnored {
		return
	}

	isFlex := g.Libraries["flex"] != nil ||
		(g.Metadata != nil && (isFlexKitType(g.Metadata.KitType) || strings.TrimSpace(g.Metadata.PipelineOverride) == pipelineCellRangerFlexV9))
	hasFlexMapping := g.Metadata != nil && (len(g.Metadata.FlexSamples) > 0 || strings.TrimSpace(g.Metadata.PipelineOverride) == pipelineCellRangerFlexSingleplexV9)
	if isFlex && hasFlexMapping && g.Metadata != nil && strings.TrimSpace(g.Metadata.PipelineOverride) == "" {
		g.Metadata.PipelineOverride = pipelineCellRangerFlexV9
	}
	needsFeatureRef := g.Libraries["protein"] != nil || g.Libraries["crispr"] != nil
	hasFeatureRef := g.Metadata != nil && (strings.TrimSpace(g.Metadata.CustomFeatureRef) != "" || len(g.Metadata.FeatureRefs) > 0)

	// Unblock previously held unknown-code, Flex, or protein/hashtag groups once pipeline_override / flex_samples / feature_refs arrives.
	if g.Status == analysisBlocked {
		canUnblockUnknown := g.HasUnknownCode && g.Metadata != nil && strings.TrimSpace(g.Metadata.PipelineOverride) != "" && (!isFlex || hasFlexMapping)
		canUnblockFlex := isFlex && hasFlexMapping && (!g.HasUnknownCode || strings.TrimSpace(g.Metadata.PipelineOverride) != "")
		canUnblockFeature := !g.HasUnknownCode && !isFlex && needsFeatureRef && hasFeatureRef
		if canUnblockUnknown || canUnblockFlex || canUnblockFeature {
			g.Status = analysisWaitingLibs
			g.BlockedReason = ""
			g.Error = ""
		} else if isFlex && !hasFlexMapping {
			g.BlockedReason = fmt.Sprintf("石墨登记为 Flex文库，等待《Flex样品子样品名称及探针》补充 %q 的子样品名称与探针编号后再启动拆分计算", g.DisplayID)
		} else if needsFeatureRef && !hasFeatureRef && len(g.MissingRoles) == 0 {
			g.BlockedReason = fmt.Sprintf("该样本含蛋白/Hashtag标签文库，等待石墨《抗体标签或蛋白信息》补充 %q 的抗体/标签名称与 Barcode 序列后自动启动合并计算", g.DisplayID)
		}
	}
	switch g.Status {
	case analysisSubmitted, analysisRunning, analysisDone, analysisFailed, analysisBlocked:
		return
	}
	// Fail-closed on multiplexed Flex libraries until sub-sample -> BC00X probe mappings are supplied.
	if isFlex && !hasFlexMapping {
		g.Status = analysisBlocked
		g.BlockedReason = fmt.Sprintf("石墨登记为 Flex文库，等待《Flex样品子样品名称及探针》补充 %q 的子样品名称与探针编号后再启动拆分计算", g.DisplayID)
		return
	}
	// Fail-closed on unrecognized sample naming unless pipeline_override is explicitly provided.
	if g.HasUnknownCode && (g.Metadata == nil || strings.TrimSpace(g.Metadata.PipelineOverride) == "") {
		g.Status = analysisBlocked
		g.BlockedReason = fmt.Sprintf("未识别的文库编号前缀 %q（不在已确认编码规则内），已暂停自动分析，待人工确认流程", g.DisplayID)
		return
	}
	if len(g.MissingRoles) > 0 {
		g.Status = analysisWaitingLibs
		return
	}
	if needsFeatureRef && !hasFeatureRef {
		g.Status = analysisBlocked
		g.BlockedReason = fmt.Sprintf("该样本含蛋白/Hashtag标签文库，等待石墨《抗体标签或蛋白信息》补充 %q 的抗体/标签名称与 Barcode 序列后自动启动合并计算", g.DisplayID)
		return
	}
	if g.Metadata == nil || (strings.TrimSpace(g.Metadata.Species) == "" && strings.TrimSpace(g.Metadata.CustomTranscriptome) == "") {
		g.Status = analysisWaitingMeta
		return
	}
	g.Status = analysisReady
}

// PrimarySampleIDs returns the preferred raw, OA, and Shimo base IDs for metadata lookup.
func (g *SampleGroupRecord) PrimarySampleIDs() (string, string) {
	for _, prefRole := range []string{"gex", "huada_cdna", "atac", "multiome_gex", "multiome_atac"} {
		if lib := g.Libraries[prefRole]; lib != nil {
			return lib.SampleID, lib.OANormalizedID
		}
	}
	roles := make([]string, 0, len(g.Libraries))
	for r := range g.Libraries {
		roles = append(roles, r)
	}
	sort.Strings(roles)
	if len(roles) > 0 {
		lib := g.Libraries[roles[0]]
		return lib.SampleID, lib.OANormalizedID
	}
	return g.DisplayID, g.DisplayID
}

func appendUniqueString(slice *[]string, val string) bool {
	if val == "" {
		return false
	}
	for _, existing := range *slice {
		if existing == val {
			return false
		}
	}
	*slice = append(*slice, val)
	return true
}

// LiveSummary is written to live-summary.json on every scheduler cycle for XiaoBa / Watch Branch UI.
type LiveSummary struct {
	UpdatedAt       time.Time           `json:"updated_at"`
	Counts          map[string]int      `json:"counts"`
	ClusterSnapshot *ClusterSnapshot    `json:"cluster_snapshot,omitempty"`
	ActiveJobs      []LiveJobEntry      `json:"active_jobs"`
	WaitingGroups   []LiveWaitingEntry  `json:"waiting_groups"`
	CompletedGroups []LiveCompleteEntry `json:"completed_groups"`
	BlockedGroups   []LiveBlockedEntry  `json:"blocked_groups"`
}

type LiveJobEntry struct {
	GroupKey   string    `json:"group_key"`
	DisplayID  string    `json:"display_id"`
	Status     string    `json:"status"`
	Pipeline   string    `json:"pipeline"`
	SGEJobID   string    `json:"sge_job_id,omitempty"`
	TargetNode string    `json:"target_node,omitempty"`
	WorkDir    string    `json:"work_dir,omitempty"`
	ArchiveDir string    `json:"archive_dir,omitempty"`
	UpdatedAt  time.Time `json:"updated_at"`
}

type LiveWaitingEntry struct {
	GroupKey     string   `json:"group_key"`
	DisplayID    string   `json:"display_id"`
	Status       string   `json:"status"`
	MissingRoles []string `json:"missing_roles,omitempty"`
	Species      string   `json:"species,omitempty"`
}

type LiveCompleteEntry struct {
	GroupKey     string            `json:"group_key"`
	DisplayID    string            `json:"display_id"`
	Pipeline     string            `json:"pipeline"`
	ArchiveDir   string            `json:"archive_dir"`
	Deliverables map[string]string `json:"deliverables,omitempty"`
	Metrics      map[string]string `json:"metrics,omitempty"`
	FinishedAt   time.Time         `json:"finished_at,omitempty"`
}

type LiveBlockedEntry struct {
	GroupKey  string `json:"group_key"`
	DisplayID string `json:"display_id"`
	Status    string `json:"status"`
	Reason    string `json:"reason"`
}

func (s *AnalysisState) BuildLiveSummary(snap *ClusterSnapshot) LiveSummary {
	summary := LiveSummary{
		UpdatedAt:       time.Now().UTC(),
		Counts:          map[string]int{},
		ClusterSnapshot: snap,
		ActiveJobs:      []LiveJobEntry{},
		WaitingGroups:   []LiveWaitingEntry{},
		CompletedGroups: []LiveCompleteEntry{},
		BlockedGroups:   []LiveBlockedEntry{},
	}
	keys := make([]string, 0, len(s.Groups))
	for k := range s.Groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		g := s.Groups[k]
		if g.ManualIgnored {
			summary.Counts["ignored"]++
			continue
		}
		summary.Counts[g.Status]++
		switch g.Status {
		case analysisSubmitted, analysisRunning:
			summary.ActiveJobs = append(summary.ActiveJobs, LiveJobEntry{
				GroupKey:   g.GroupKey,
				DisplayID:  g.DisplayID,
				Status:     g.Status,
				Pipeline:   g.Pipeline,
				SGEJobID:   g.SGEJobID,
				TargetNode: g.TargetNode,
				WorkDir:    g.WorkDir,
				ArchiveDir: g.ArchiveDir,
				UpdatedAt:  g.UpdatedAt,
			})
		case analysisWaitingLibs, analysisWaitingMeta, analysisReady:
			species := ""
			if g.Metadata != nil {
				species = g.Metadata.Species
			}
			summary.WaitingGroups = append(summary.WaitingGroups, LiveWaitingEntry{
				GroupKey:     g.GroupKey,
				DisplayID:    g.DisplayID,
				Status:       g.Status,
				MissingRoles: g.MissingRoles,
				Species:      species,
			})
		case analysisDone:
			summary.CompletedGroups = append(summary.CompletedGroups, LiveCompleteEntry{
				GroupKey:     g.GroupKey,
				DisplayID:    g.DisplayID,
				Pipeline:     g.Pipeline,
				ArchiveDir:   g.ArchiveDir,
				Deliverables: g.Deliverables,
				Metrics:      g.Metrics,
				FinishedAt:   g.FinishedAt,
			})
		case analysisFailed, analysisBlocked:
			reason := g.BlockedReason
			if reason == "" {
				reason = g.Error
			}
			summary.BlockedGroups = append(summary.BlockedGroups, LiveBlockedEntry{
				GroupKey:  g.GroupKey,
				DisplayID: g.DisplayID,
				Status:    g.Status,
				Reason:    reason,
			})
		}
	}
	return summary
}
