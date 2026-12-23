package main

import (
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// ParsedFastq represents vendor FASTQ naming parsed into Cell Ranger / Huada components.
type ParsedFastq struct {
	OriginalRelPath string
	SampleID        string
	SampleCode      *SampleCodeInfo
	Lane            int    // 1-based lane number (defaults to 1 when unspecified)
	HasExplicitLane bool
	Read            string // R1, R2, I1, I2
}

// RenameEntry maps one verified vendor FASTQ file to its standardized symlink target.
type RenameEntry struct {
	SampleID        string          `json:"sample_id"`
	OANormalizedID  string          `json:"oa_normalized_id,omitempty"`
	KitCategory     string          `json:"kit_category,omitempty"`
	LibraryRole     string          `json:"library_role,omitempty"`
	Platform        string          `json:"platform,omitempty"`
	Lane            string          `json:"lane"`
	Read            string          `json:"read"`
	OriginalRelPath string          `json:"original_rel_path"`
	StandardRelPath string          `json:"standardized_rel_path"` // relative to delivery dir
	LinkTarget      string          `json:"link_target"`           // relative symlink target from standardized/<sample>/
	CodeInfo        *SampleCodeInfo `json:"-"`
}

// RenameManifest is written to <delivery_dir>/standardized/rename-manifest.json.
type RenameManifest struct {
	Version      int           `json:"version"`
	TaskID       string        `json:"task_id"`
	Vendor       string        `json:"vendor"`
	SourceURI    string        `json:"source_uri"`
	DeliveryDir  string        `json:"delivery_dir"`
	Entries      []RenameEntry `json:"entries"`
	SkippedFiles []string      `json:"skipped_files,omitempty"`
}

var (
	// Standard Illumina / Xingyuan: AM5CFX486_S99_L999_R1_001.fastq.gz
	illuminaFastqRe = regexp.MustCompile(`^(.+?)_S(\d+)_L(\d{1,3})_(R[12]|I[12])_001\.(?:fastq|fq)\.gz$`)
	// Multi-lane with explicit _L<n>_<1|2|R1|R2>[_001]: AM3HX599_L1_1.fq.gz or AM5CFX499_L001_R1_001.fastq.gz
	laneFastqRe = regexp.MustCompile(`^(.+?)(?:-[ATGC]+)?(?:_S\d+)?_L(\d{1,3})_(R?[12]|I[12])(?:_\d{3})?\.(?:fastq|fq)\.gz$`)
	// Simple Novogene / Haplox / Huada single-lane: AM3HX599-1.fq.gz, AM5CFX499_R1_001.fastq.gz, OMGI1099_R2_001.fastq.gz
	simpleFastqRe = regexp.MustCompile(`^(.+?)[_-](R?[12]|I[12])(?:_\d{3})?\.(?:fastq|fq)\.gz$`)
	// Embedded Yunzhun sample ID inside a broader filename stem (e.g. JZ26356490-AM5CFX506-1-AM5CFX506-1_combined)
	embeddedSampleRe = regexp.MustCompile(`(?i)(?:^|[_\-])((?:AM3(?:PHX|HX|PH|H)|AM5(?:CFX|TFX|BFX|PFX|RFX|FX|CF|TF|BF|PF|RF|F)|CMGI|OMGI|HAT|Fix|AT)\d{1,6}(?:-\d{1,2})?|MA\d{1,6}[AG]|20\d{6}-F\d{1,3})(?:$|[_\-])`)
)

func isFastqFilename(name string) bool {
	lower := strings.ToLower(path.Base(name))
	return strings.HasSuffix(lower, ".fastq.gz") || strings.HasSuffix(lower, ".fq.gz")
}

func normalizeReadTag(raw string) string {
	switch strings.ToUpper(raw) {
	case "1", "R1":
		return "R1"
	case "2", "R2":
		return "R2"
	case "I1":
		return "I1"
	case "I2":
		return "I2"
	default:
		return strings.ToUpper(raw)
	}
}

func resolveSampleFromStem(stem, relPath string) (string, *SampleCodeInfo) {
	// 1. Direct match on stem.
	if info, ok := ParseSampleCode(stem); ok {
		return info.RawID, &info
	}
	// 2. Embedded Yunzhun sample code in filename stem (e.g. 261128_AM3HX586 or AM3HX599-1).
	if m := embeddedSampleRe.FindStringSubmatch(stem); len(m) == 2 {
		if info, ok := ParseSampleCode(m[1]); ok {
			return info.RawID, &info
		}
	}
	// 3. Check parent directory name in case filename is generic (e.g. AM3HX599/lane1_1.fq.gz).
	dir := path.Dir(relPath)
	if dir != "." && dir != "" {
		baseDir := path.Base(dir)
		if info, ok := ParseSampleCode(baseDir); ok {
			return info.RawID, &info
		}
		if m := embeddedSampleRe.FindStringSubmatch(baseDir); len(m) == 2 {
			if info, ok := ParseSampleCode(m[1]); ok {
				return info.RawID, &info
			}
		}
	}
	// 4. Fallback: sanitize stem (remove spaces) so non-standard samples still rename deterministically.
	clean := strings.TrimSpace(strings.ReplaceAll(stem, " ", "_"))
	return clean, nil
}

// ParseVendorFastq parses a vendor-delivered FASTQ relative path.
func ParseVendorFastq(relPath string) (ParsedFastq, bool) {
	relPath = strings.TrimPrefix(path.Clean(strings.ReplaceAll(relPath, "\\", "/")), "./")
	if !isFastqFilename(relPath) {
		return ParsedFastq{}, false
	}
	base := path.Base(relPath)
	var stem, read string
	lane := 1
	hasLane := false

	switch {
	case illuminaFastqRe.MatchString(base):
		m := illuminaFastqRe.FindStringSubmatch(base)
		stem = m[1]
		if n, err := strconv.Atoi(m[3]); err == nil && n > 0 {
			lane = n
			hasLane = true
		}
		read = normalizeReadTag(m[4])
	case laneFastqRe.MatchString(base):
		m := laneFastqRe.FindStringSubmatch(base)
		stem = m[1]
		if n, err := strconv.Atoi(m[2]); err == nil && n > 0 {
			lane = n
			hasLane = true
		}
		read = normalizeReadTag(m[3])
	case simpleFastqRe.MatchString(base):
		m := simpleFastqRe.FindStringSubmatch(base)
		stem = m[1]
		read = normalizeReadTag(m[2])
	default:
		return ParsedFastq{}, false
	}

	sampleID, codeInfo := resolveSampleFromStem(stem, relPath)
	if sampleID == "" || strings.ContainsAny(sampleID, "/\\ \t\r\n") || sampleID == "." || sampleID == ".." {
		return ParsedFastq{}, false
	}
	return ParsedFastq{
		OriginalRelPath: relPath,
		SampleID:        sampleID,
		SampleCode:      codeInfo,
		Lane:            lane,
		HasExplicitLane: hasLane,
		Read:            read,
	}, true
}

// BuildRenamePlan converts verified relative file paths into collision-free Cell Ranger standard
// symlink targets (<sample>_S1_L00X_R1/2_001.fastq.gz) while preserving original files untouched.
func BuildRenamePlan(files []string) ([]RenameEntry, []string, error) {
	sorted := append([]string(nil), files...)
	sort.Strings(sorted)

	var parsed []ParsedFastq
	var skipped []string
	for _, f := range sorted {
		clean := strings.TrimPrefix(path.Clean(strings.ReplaceAll(f, "\\", "/")), "./")
		if clean == "" || strings.HasPrefix(clean, "standardized/") {
			continue
		}
		if !isFastqFilename(clean) {
			skipped = append(skipped, clean)
			continue
		}
		p, ok := ParseVendorFastq(clean)
		if !ok {
			return nil, nil, fmt.Errorf("cannot parse FASTQ naming for %q", clean)
		}
		parsed = append(parsed, p)
	}

	// Detect per-sample lane assignments so multi-lane files without explicit lane tags
	// (e.g. different subdirectories or batches for the same sample) get L001, L002... without collision.
	usedKey := map[string]bool{}
	groupLane := map[string]int{} // sample + "|" + dir/stem prefix -> assigned lane
	nextLane := map[string]int{}

	// Reserve explicit lanes first.
	for _, p := range parsed {
		if p.HasExplicitLane {
			if p.Lane > nextLane[p.SampleID] {
				nextLane[p.SampleID] = p.Lane
			}
		}
	}

	var entries []RenameEntry
	for _, p := range parsed {
		lane := p.Lane
		if !p.HasExplicitLane {
			// Group R1/R2 pairs that share the same directory and base prefix into the same lane.
			pairGroup := p.SampleID + "|" + fastqPairGroupKey(p.OriginalRelPath)
			if assigned, ok := groupLane[pairGroup]; ok {
				lane = assigned
			} else {
				cand := 1
				for usedKey[fmt.Sprintf("%s|L%03d|%s", p.SampleID, cand, p.Read)] {
					cand++
				}
				if cand <= nextLane[p.SampleID] && usedKey[fmt.Sprintf("%s|L%03d|%s", p.SampleID, cand, p.Read)] {
					cand = nextLane[p.SampleID] + 1
				}
				groupLane[pairGroup] = cand
				if cand > nextLane[p.SampleID] {
					nextLane[p.SampleID] = cand
				}
				lane = cand
			}
		}
		key := fmt.Sprintf("%s|L%03d|%s", p.SampleID, lane, p.Read)
		if usedKey[key] {
			return nil, nil, fmt.Errorf("duplicate target FASTQ slot %s from %q", key, p.OriginalRelPath)
		}
		usedKey[key] = true

		laneStr := fmt.Sprintf("L%03d", lane)
		stdName := fmt.Sprintf("%s_S1_%s_%s_001.fastq.gz", p.SampleID, laneStr, p.Read)
		stdRel := path.Join("standardized", p.SampleID, stdName)
		// standardized/<SampleID>/<stdName> -> ../../<OriginalRelPath>
		linkTarget := path.Join("..", "..", p.OriginalRelPath)

		entry := RenameEntry{
			SampleID:        p.SampleID,
			Lane:            laneStr,
			Read:            p.Read,
			OriginalRelPath: p.OriginalRelPath,
			StandardRelPath: stdRel,
			LinkTarget:      linkTarget,
			CodeInfo:        p.SampleCode,
		}
		if p.SampleCode != nil {
			entry.OANormalizedID = p.SampleCode.OANormalizedID
			entry.KitCategory = p.SampleCode.KitCategory
			entry.LibraryRole = p.SampleCode.LibraryRole
			entry.Platform = p.SampleCode.Platform
		}
		entries = append(entries, entry)
	}
	return entries, skipped, nil
}

func fastqPairGroupKey(relPath string) string {
	dir := path.Dir(relPath)
	base := path.Base(relPath)
	if m := simpleFastqRe.FindStringSubmatch(base); len(m) == 3 {
		return dir + "/" + m[1]
	}
	return dir + "/" + base
}

// buildRenameSymlinkScript generates a safe POSIX sh script that creates relative symlinks
// inside <deliveryDir>/standardized/ and writes rename-manifest.json.
func buildRenameSymlinkScript(deliveryDir string, manifest RenameManifest) (string, error) {
	if !path.IsAbs(deliveryDir) || strings.ContainsAny(deliveryDir, "\r\n\x00") {
		return "", fmt.Errorf("invalid delivery dir %q", deliveryDir)
	}
	rawJSON, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("set -eu\numask 022\n")
	fmt.Fprintf(&b, "dest=%s\n", shellQuote(deliveryDir))
	b.WriteString("mkdir -p -- \"$dest/standardized\"\n")
	for _, e := range manifest.Entries {
		if !safeRelative(e.OriginalRelPath) || !safeRelative(e.StandardRelPath) {
			return "", fmt.Errorf("unsafe rename path %q -> %q", e.OriginalRelPath, e.StandardRelPath)
		}
		sampleDir := path.Dir(e.StandardRelPath)
		fmt.Fprintf(&b, "mkdir -p -- \"$dest/\"%s\n", shellQuote(sampleDir))
		fmt.Fprintf(&b, "ln -sfn -- %s \"$dest/\"%s\n", shellQuote(e.LinkTarget), shellQuote(e.StandardRelPath))
	}
	fmt.Fprintf(&b, "printf '%%s\\n' %s > \"$dest/standardized/rename-manifest.json\"\n", shellQuote(string(rawJSON)))
	return b.String(), nil
}
