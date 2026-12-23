package main

import (
	"regexp"
	"strings"
)

// SampleCodeInfo describes a parsed Yunzhun library/sample identifier.
// Primary matching follows vendor-delivered IDs (e.g. AM3HX599, AM5CFX486, CMGI1062),
// while OANormalizedID strips the AccuraMed AM3/AM5 prefix to match yunzhun-light-oa IDs.
type SampleCodeInfo struct {
	RawID          string `json:"raw_id"`                     // Vendor-facing ID, e.g. AM3HX599
	OANormalizedID string `json:"oa_normalized_id"`           // OA internal ID, e.g. HX599
	Prefix         string `json:"prefix"`                     // Normalized prefix without AM3/AM5, e.g. HX, CFX, CMGI
	Serial         string `json:"serial"`                     // Numeric serial shared across sibling libraries, e.g. 599
	Suffix         string `json:"suffix,omitempty"`           // Multiome suffix A or G
	KitCategory    string `json:"kit_category"`               // Human-readable kit/product family
	LibraryRole    string `json:"library_role"`               // gex / tcr / bcr / protein / crispr / atac / multiome_atac / multiome_gex / flex / huada_cdna / huada_oligo / huada_atac
	Platform       string `json:"platform"`                   // 10x / huada
	PairedRole     string `json:"paired_role,omitempty"`      // Expected required companion role (e.g. huada_oligo for huada_cdna)
}

type samplePrefixRule struct {
	pattern     *regexp.Regexp
	prefix      string
	kitCategory string
	role        string
	platform    string
	pairedRole  string
}

// Ordered from most specific prefix to shortest to avoid partial matches.
var samplePrefixRules = []samplePrefixRule{
	// 10x 3' v4 (GEMX) + protein / GEX
	{regexp.MustCompile(`^(?:AM3)?(PHX)(\d{1,6}(?:-\d{1,2})?)$`), "PHX", "10X 3端 v4（GEMX）+表面蛋白", "protein", "10x", "gex"},
	{regexp.MustCompile(`^(?:AM3)?(HX)(\d{1,6}(?:-\d{1,2})?)$`), "HX", "10X 3端 v4（GEMX）", "gex", "10x", ""},
	// 10x 3' v3.1 + protein / GEX
	{regexp.MustCompile(`^(?:AM3)?(PH)(\d{1,6}(?:-\d{1,2})?)$`), "PH", "10X 3端 v3.1+表面蛋白", "protein", "10x", "gex"},
	{regexp.MustCompile(`^(?:AM3)?(H)(\d{1,6}(?:-\d{1,2})?)$`), "H", "10X 3端 v3.1", "gex", "10x", ""},
	// 10x 5' v3 (GEMX)
	{regexp.MustCompile(`^(?:AM5)?(CFX)(\d{1,6}(?:-\d{1,2})?)$`), "CFX", "10X 5端 v3（GEMX）", "gex", "10x", ""},
	{regexp.MustCompile(`^(?:AM5)?(TFX)(\d{1,6}(?:-\d{1,2})?)$`), "TFX", "10X 5端 v3（GEMX）+TCR", "tcr", "10x", "gex"},
	{regexp.MustCompile(`^(?:AM5)?(BFX)(\d{1,6}(?:-\d{1,2})?)$`), "BFX", "10X 5端 v3（GEMX）+BCR", "bcr", "10x", "gex"},
	{regexp.MustCompile(`^(?:AM5)?(PFX)(\d{1,6}(?:-\d{1,2})?)$`), "PFX", "10X 5端 v3（GEMX）+表面蛋白", "protein", "10x", "gex"},
	{regexp.MustCompile(`^(?:AM5)?(RFX)(\d{1,6}(?:-\d{1,2})?)$`), "RFX", "10X 5端 v3（GEMX）+CRISPR", "crispr", "10x", "gex"},
	{regexp.MustCompile(`^(?:AM5)?(FX)(\d{1,6}(?:-\d{1,2})?)$`), "FX", "10X 5端 v3（GEMX）", "gex", "10x", ""},
	// 10x 5' v2
	{regexp.MustCompile(`^(?:AM5)?(CF)(\d{1,6}(?:-\d{1,2})?)$`), "CF", "10X 5端 v2", "gex", "10x", ""},
	{regexp.MustCompile(`^(?:AM5)?(TF)(\d{1,6}(?:-\d{1,2})?)$`), "TF", "10X 5端 v2+TCR", "tcr", "10x", "gex"},
	{regexp.MustCompile(`^(?:AM5)?(BF)(\d{1,6}(?:-\d{1,2})?)$`), "BF", "10X 5端 v2+BCR", "bcr", "10x", "gex"},
	{regexp.MustCompile(`^(?:AM5)?(PF)(\d{1,6}(?:-\d{1,2})?)$`), "PF", "10X 5端 v2+表面蛋白", "protein", "10x", "gex"},
	{regexp.MustCompile(`^(?:AM5)?(RF)(\d{1,6}(?:-\d{1,2})?)$`), "RF", "10X 5端 v2+CRISPR", "crispr", "10x", "gex"},
	{regexp.MustCompile(`^(?:AM5)?(F)(\d{1,6}(?:-\d{1,2})?)$`), "F", "10X 5端 v2", "gex", "10x", ""},
	// 10x Multiome ATAC+RNA
	{regexp.MustCompile(`^(MA)(\d{1,6})([AG])$`), "MA", "10X Multiome ATAC+RNA", "multiome", "10x", ""},
	// 10x ATAC v2
	{regexp.MustCompile(`^(AT)(\d{1,6}(?:-\d{1,2})?)$`), "AT", "10X ATAC v2", "atac", "10x", ""},
	// 10x Flex (case-insensitive Fix or date-prefixed Flex batch e.g. 20261207-F1, 20261210-F1)
	{regexp.MustCompile(`^(?i)(Fix)(\d{1,6}(?:-\d{1,2})?)$`), "Fix", "10X Flex", "flex", "10x", ""},
	{regexp.MustCompile(`(?i)^(20\d{6}-F)(\d{1,3})$`), "DateFlex", "10X Flex", "flex", "10x", ""},
	// Huada (BGI/MGI) 3' C4 cDNA + oligo & ATAC
	{regexp.MustCompile(`^(CMGI)(\d{1,6}(?:-\d{1,2})?)$`), "CMGI", "华大3端", "huada_cdna", "huada", "huada_oligo"},
	{regexp.MustCompile(`^(OMGI)(\d{1,6}(?:-\d{1,2})?)$`), "OMGI", "华大3端", "huada_oligo", "huada", "huada_cdna"},
	{regexp.MustCompile(`^(HAT)(\d{1,6}(?:-\d{1,2})?)$`), "HAT", "华大ATAC", "huada_atac", "huada", ""},
}

// ParseSampleCode parses a Yunzhun sample/library ID (with or without AM3/AM5 prefix).
func ParseSampleCode(code string) (SampleCodeInfo, bool) {
	trimmed := strings.TrimSpace(code)
	if trimmed == "" {
		return SampleCodeInfo{}, false
	}
	for _, r := range samplePrefixRules {
		m := r.pattern.FindStringSubmatch(trimmed)
		if m == nil {
			continue
		}
		info := SampleCodeInfo{
			RawID:       trimmed,
			Prefix:      r.prefix,
			Serial:      m[2],
			KitCategory: r.kitCategory,
			LibraryRole: r.role,
			Platform:    r.platform,
			PairedRole:  r.pairedRole,
		}
		if r.prefix == "MA" && len(m) >= 4 {
			info.Suffix = strings.ToUpper(m[3])
			info.OANormalizedID = "MA" + m[2] + info.Suffix
			if info.Suffix == "A" {
				info.LibraryRole = "multiome_atac"
				info.PairedRole = "multiome_gex"
			} else {
				info.LibraryRole = "multiome_gex"
				info.PairedRole = "multiome_atac"
			}
			return info, true
		}
		if r.prefix == "DateFlex" {
			info.OANormalizedID = strings.ToUpper(m[1]) + m[2]
			return info, true
		}
		info.OANormalizedID = r.prefix + m[2]
		return info, true
	}
	return SampleCodeInfo{}, false
}

// IsGEMX reports whether this 10x library uses GEM-X chemistry (ID prefix contains 'X'),
// which routes to cellranger-9.0.1 instead of cellranger-7.1.0 per Yunzhun rules.
func (s SampleCodeInfo) IsGEMX() bool {
	if s.Platform != "10x" {
		return false
	}
	switch s.Prefix {
	case "HX", "PHX", "CFX", "TFX", "BFX", "PFX", "RFX", "FX":
		return true
	default:
		return false
	}
}

// SampleGroupKey returns the canonical grouping key that links sibling libraries of the same
// biological sample (e.g. CFX486+TFX486+BFX486, CMGI1065+OMGI1065, MA18A+MA18G).
func (s SampleCodeInfo) SampleGroupKey() string {
	switch s.Prefix {
	case "HX", "PHX":
		return "3GEMX-" + s.Serial
	case "H", "PH":
		return "3V3-" + s.Serial
	case "CFX", "TFX", "BFX", "PFX", "RFX", "FX":
		return "5GEMX-" + s.Serial
	case "CF", "TF", "BF", "PF", "RF", "F":
		return "5V2-" + s.Serial
	case "MA":
		return "MA-" + s.Serial
	case "AT":
		return "AT-" + s.Serial
	case "Fix":
		return "FIX-" + s.Serial
	case "DateFlex":
		return "FLEX-" + s.OANormalizedID
	case "CMGI", "OMGI":
		return "HUADA-" + s.Serial
	case "HAT":
		return "HAT-" + s.Serial
	default:
		if s.OANormalizedID != "" {
			return "CUSTOM-" + s.OANormalizedID
		}
		return "CUSTOM-" + s.RawID
	}
}

// ShimoBaseID converts a vendor or library ID into the base tracking ID recorded in Yunzhun's
// Shimo master project spreadsheet 《云珠广州项目表（新）》:
//   - 3' libraries (AM3HX599, AM3PHX599, HX599) -> HX599 (H/PH -> H<serial>)
//   - 5' libraries (AM5CFX486, AM5TFX486, AM5BFX486, FX486) -> FX486 (CF/TF/BF/F -> F<serial>)
//   - Huada 3' (CMGI1062, OMGI1062) -> MGI1062
//   - Multiome (MA18A, MA18G) -> MA18
//   - ATAC / Flex (AT410, HAT3, Fix12) -> AT410 / HAT3 / Fix12
func (s SampleCodeInfo) ShimoBaseID() string {
	switch s.Prefix {
	case "HX", "PHX":
		return "HX" + s.Serial
	case "H", "PH":
		return "H" + s.Serial
	case "CFX", "TFX", "BFX", "PFX", "RFX", "FX":
		return "FX" + s.Serial
	case "CF", "TF", "BF", "PF", "RF", "F":
		return "F" + s.Serial
	case "CMGI", "OMGI":
		return "MGI" + s.Serial
	case "MA":
		return "MA" + s.Serial
	case "AT", "HAT", "Fix":
		return s.Prefix + s.Serial
	case "DateFlex":
		return s.OANormalizedID
	default:
		if s.OANormalizedID != "" {
			return s.OANormalizedID
		}
		return s.RawID
	}
}

// ShimoParentBaseID strips an optional "-<subnum>" sub-library suffix (e.g. FX506-1 -> FX506)
// when a split sub-library inherits species/client metadata from its parent Shimo row.
func (s SampleCodeInfo) ShimoParentBaseID() string {
	base := s.ShimoBaseID()
	if s.Prefix == "DateFlex" {
		return base
	}
	if idx := strings.IndexByte(s.Serial, '-'); idx > 0 {
		parent := s
		parent.Serial = s.Serial[:idx]
		return parent.ShimoBaseID()
	}
	return base
}

// sampleTokenPattern finds vendor-style Yunzhun sample IDs in email text or tables.
// Serial numbers are bounded to 1-6 digits so concatenated plain-text table cells
// (e.g. AM5CFX486691586224 from missing spaces between Sample and Raw_Read) are rejected.
var sampleTokenPattern = regexp.MustCompile(`\b(?:AM3(?:PHX|HX|PH|H)|AM5(?:CFX|TFX|BFX|PFX|RFX|FX|CF|TF|BF|PF|RF|F)|CMGI|OMGI|HAT|Fix|AT)\d{1,6}(?:-\d{1,2})?\b|\bMA\d{1,6}[AG]\b|(?i)\b20\d{6}-F\d{1,3}\b`)

// ExtractSampleCodes extracts deduplicated Yunzhun sample codes in appearance order.
func ExtractSampleCodes(text string) []SampleCodeInfo {
	matches := sampleTokenPattern.FindAllString(text, -1)
	seen := map[string]bool{}
	var out []SampleCodeInfo
	for _, m := range matches {
		if seen[m] {
			continue
		}
		if info, ok := ParseSampleCode(m); ok {
			seen[m] = true
			out = append(out, info)
		}
	}
	return out
}
