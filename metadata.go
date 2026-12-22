package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// FlexSubSample maps one biological sub-sample inside a multiplexed 10x Flex library
// to its probe barcode(s) (e.g. "①NO-S+sham" -> SampleID "1_NO-S_sham", ProbeBarcodeIDs "BC002").
type FlexSubSample struct {
	SampleID        string `yaml:"sample_id,omitempty" json:"sample_id,omitempty"`
	OriginalName    string `yaml:"original_name,omitempty" json:"original_name,omitempty"`
	ProbeBarcodeIDs string `yaml:"probe_barcode_ids,omitempty" json:"probe_barcode_ids,omitempty"`
}

// SampleMetadata holds biological and project context needed to dispatch standard bioinfo pipelines.
// In Phase B this can be supplied by a local YAML/JSON file and/or Zhonghui's yunzhun-light-oa API.
type SampleMetadata struct {
	SampleID            string          `yaml:"sample_id,omitempty" json:"sample_id,omitempty"`
	OANormalizedID      string          `yaml:"oa_normalized_id,omitempty" json:"oa_normalized_id,omitempty"`
	Species             string          `yaml:"species,omitempty" json:"species,omitempty"`
	KitType             string          `yaml:"kit_type,omitempty" json:"kit_type,omitempty"`
	ExpectedRoles       []string        `yaml:"expected_roles,omitempty" json:"expected_roles,omitempty"`
	Grade               string          `yaml:"grade,omitempty" json:"grade,omitempty"`
	ForceCells          int             `yaml:"force_cells,omitempty" json:"force_cells,omitempty"`
	OrderID             string          `yaml:"order_id,omitempty" json:"order_id,omitempty"`
	ClientName          string          `yaml:"client_name,omitempty" json:"client_name,omitempty"`
	SampleName          string          `yaml:"sample_name,omitempty" json:"sample_name,omitempty"`
	PipelineOverride    string          `yaml:"pipeline_override,omitempty" json:"pipeline_override,omitempty"`
	CustomTranscriptome string          `yaml:"custom_transcriptome,omitempty" json:"custom_transcriptome,omitempty"`
	CustomVDJRef        string          `yaml:"custom_vdj_ref,omitempty" json:"custom_vdj_ref,omitempty"`
	CustomFeatureRef    string          `yaml:"custom_feature_ref,omitempty" json:"custom_feature_ref,omitempty"`
	CustomProbeSet      string          `yaml:"custom_probe_set,omitempty" json:"custom_probe_set,omitempty"`
	FlexSamples         []FlexSubSample `yaml:"flex_samples,omitempty" json:"flex_samples,omitempty"`
	Source              string          `yaml:"source,omitempty" json:"source,omitempty"`
}

// GenomeRefs stores reference genome paths per modality for one species.
type GenomeRefs struct {
	GEX          string `yaml:"gex,omitempty" json:"gex,omitempty"`
	VDJ          string `yaml:"vdj,omitempty" json:"vdj,omitempty"`
	ATAC         string `yaml:"atac,omitempty" json:"atac,omitempty"`
	Multiome     string `yaml:"multiome,omitempty" json:"multiome,omitempty"`
	HuadaRNA     string `yaml:"huada_rna,omitempty" json:"huada_rna,omitempty"`
	FlexProbeSet string `yaml:"flex_probe_set,omitempty" json:"flex_probe_set,omitempty"`
}

// defaultYunzhunGenomeRefs encodes the official 2020-A / Huada / Flex v1.0.1 (2020-A) reference paths confirmed by Yunzhun staff.
var defaultYunzhunGenomeRefs = map[string]GenomeRefs{
	"Homo_sapiens": {
		GEX:          "/share/database/genome/Homo_sapiens/transcriptome/10x/refdata-gex-GRCh38-2020-A",
		VDJ:          "/share/database/genome/Homo_sapiens/vdj/refdata-cellranger-vdj-GRCh38-alts-ensembl-5.0.0",
		ATAC:         "/share/database/genome/Homo_sapiens/atac/10x/refdata-cellranger-arc-GRCh38-2020-A-2.0.0",
		Multiome:     "/share/database/genome/Homo_sapiens/gex-atac/10x/refdata-cellranger-arc-GRCh38-2020-A-2.0.0",
		HuadaRNA:     "/share/database/genome/Homo_sapiens/transcriptome/huada/gencode.v32",
		FlexProbeSet: "/share/apps/10x/cellranger-9.0.1/probe_sets/Chromium_Human_Transcriptome_Probe_Set_v1.0.1_GRCh38-2020-A.csv",
	},
	"Mus_musculus": {
		GEX:          "/share/database/genome/Mus_musculus/transcriptome/10x/refdata-gex-mm10-2020-A",
		VDJ:          "/share/database/genome/Mus_musculus/vdj/refdata-cellranger-vdj-GRCm38-alts-ensembl-5.0.0",
		ATAC:         "/share/database/genome/Mus_musculus/atac/10x/refdata-cellranger-arc-mm10-2020-A-2.0.0",
		Multiome:     "/share/database/genome/Mus_musculus/gex-atac/10x/refdata-cellranger-arc-mm10-2020-A-2.0.0",
		HuadaRNA:     "/share/database/genome/Mus_musculus/transcriptome/huada/gencode.vM23",
		FlexProbeSet: "/share/apps/10x/cellranger-9.0.1/probe_sets/Chromium_Mouse_Transcriptome_Probe_Set_v1.0.1_mm10-2020-A.csv",
	},
	"Rattus_norvegicus": {
		// Verified on master01 (/share/home/rryang/scRNA/common/huada-node.sh): single unambiguous Huada rat reference.
		// 10x rat (Rn6 vs mRatBN7.2) intentionally omitted until needed so 10x rat fails closed for confirmation.
		HuadaRNA: "/share/database/genome/Rattus_norvegicus/transcriptome/huada",
	},
}

// NormalizeSpecies canonicalizes common Chinese/English/assembly species names to cluster directory keys.
func NormalizeSpecies(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	lower := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(s, "-", "_"), " ", "_"))
	switch lower {
	case "人", "人类", "human", "homo_sapiens", "homosapiens", "grch38", "hg38", "hsapiens":
		return "Homo_sapiens"
	case "鼠", "小鼠", "mouse", "mus_musculus", "musmusculus", "mm10", "grcm38", "mmusculus":
		return "Mus_musculus"
	case "大鼠", "rat", "rattus_norvegicus", "rn6", "rn7", "mratbn7", "mratbn7.2":
		return "Rattus_norvegicus"
	case "斑马鱼", "zebrafish", "danio_rerio":
		return "Danio_rerio"
	case "猪", "pig", "sus_scrofa":
		return "Sus_scrofa"
	case "食蟹猴", "猴", "macaca_fascicularis", "cyno", "cynomolgus":
		return "Macaca_fascicularis"
	case "恒河猴", "macaca_mulatta", "rhesus":
		return "Macaca_mulatta"
	default:
		// Preserve custom species tokens (e.g. Macaca_fascicularis) so YAML overrides can match them.
		return strings.TrimSpace(raw)
	}
}

// candidateSampleLookupKeys returns deduplicated uppercase lookup keys in priority order:
// vendor raw ID -> OA normalized ID -> Shimo master-table base ID (e.g. AM5CFX486 -> CFX486 -> FX486, CMGI1062 -> MGI1062).
func candidateSampleLookupKeys(rawID, oaID string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		k := strings.ToUpper(strings.TrimSpace(s))
		if k != "" && !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	add(rawID)
	add(oaID)
	for _, seed := range []string{rawID, oaID} {
		if info, ok := ParseSampleCode(seed); ok {
			add(info.OANormalizedID)
			add(info.ShimoBaseID())
		}
	}
	return out
}

// ResolveReference returns the cluster reference path for (species, modality).
// Modality must be one of: gex, vdj, atac, multiome, huada_rna.
func ResolveReference(species, modality string, overrides map[string]GenomeRefs) (string, error) {
	norm := NormalizeSpecies(species)
	if norm == "" {
		return "", errors.New("species is empty")
	}
	lookup := func(m map[string]GenomeRefs) string {
		if m == nil {
			return ""
		}
		refs, ok := m[norm]
		if !ok {
			for k, v := range m {
				if strings.EqualFold(NormalizeSpecies(k), norm) {
					refs = v
					ok = true
					break
				}
			}
		}
		if !ok {
			return ""
		}
		switch strings.ToLower(strings.TrimSpace(modality)) {
		case "gex":
			return strings.TrimSpace(refs.GEX)
		case "vdj":
			return strings.TrimSpace(refs.VDJ)
		case "atac":
			return strings.TrimSpace(refs.ATAC)
		case "multiome":
			return strings.TrimSpace(refs.Multiome)
		case "huada_rna":
			return strings.TrimSpace(refs.HuadaRNA)
		case "flex_probe_set":
			return strings.TrimSpace(refs.FlexProbeSet)
		default:
			return ""
		}
	}
	if p := lookup(overrides); p != "" {
		return p, nil
	}
	if p := lookup(defaultYunzhunGenomeRefs); p != "" {
		return p, nil
	}
	if norm == "Rattus_norvegicus" && !strings.EqualFold(strings.TrimSpace(modality), "huada_rna") {
		return "", fmt.Errorf("no reference genome configured for species=%q modality=%q (10x 大鼠集群同时存在 Rn6 与 mRatBN7.2，需与生信确认版本)", norm, modality)
	}
	return "", fmt.Errorf("no reference genome configured for species=%q modality=%q", norm, modality)
}

// MetadataProvider abstracts sample metadata lookup (local YAML/JSON or Yunzhun OA).
type MetadataProvider interface {
	Lookup(ctx context.Context, rawID, oaID string) (SampleMetadata, bool, error)
}

// LocalMetadataFile defines the schema for a local YAML/JSON metadata mapping file.
type LocalMetadataFile struct {
	DefaultSpecies string                    `yaml:"default_species,omitempty" json:"default_species,omitempty"`
	Samples        map[string]SampleMetadata `yaml:"samples,omitempty" json:"samples,omitempty"`
}

// LocalMetadataProvider serves metadata from an in-memory map loaded from YAML or JSON.
type LocalMetadataProvider struct {
	DefaultSpecies string
	byKey          map[string]SampleMetadata
}

func LoadLocalMetadataProvider(filename string) (*LocalMetadataProvider, error) {
	b, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}
	var doc LocalMetadataFile
	ext := strings.ToLower(filepath.Ext(filename))
	if ext == ".json" {
		if err := json.Unmarshal(b, &doc); err != nil {
			return nil, fmt.Errorf("parse metadata JSON %s: %w", filename, err)
		}
	} else {
		if err := yaml.Unmarshal(b, &doc); err != nil {
			return nil, fmt.Errorf("parse metadata YAML %s: %w", filename, err)
		}
	}
	p := &LocalMetadataProvider{
		DefaultSpecies: NormalizeSpecies(doc.DefaultSpecies),
		byKey:          make(map[string]SampleMetadata, len(doc.Samples)*2),
	}
	for k, v := range doc.Samples {
		entry := v
		if entry.SampleID == "" {
			entry.SampleID = strings.TrimSpace(k)
		}
		if entry.Species != "" {
			entry.Species = NormalizeSpecies(entry.Species)
		}
		if len(entry.FlexSamples) > 0 {
			normFlex, err := NormalizeAndValidateFlexSamples(entry.FlexSamples)
			if err != nil {
				return nil, fmt.Errorf("sample %s invalid flex_samples: %w", entry.SampleID, err)
			}
			entry.FlexSamples = normFlex
			if strings.TrimSpace(entry.PipelineOverride) == "" {
				entry.PipelineOverride = pipelineCellRangerFlexV9
			}
		}
		if entry.Source == "" {
			entry.Source = "local"
		}
		p.byKey[strings.ToUpper(strings.TrimSpace(k))] = entry
		if entry.OANormalizedID != "" {
			p.byKey[strings.ToUpper(strings.TrimSpace(entry.OANormalizedID))] = entry
		}
		if info, ok := ParseSampleCode(entry.SampleID); ok {
			p.byKey[strings.ToUpper(info.OANormalizedID)] = entry
			if baseKey := strings.ToUpper(info.ShimoBaseID()); baseKey != "" {
				if _, exists := p.byKey[baseKey]; !exists {
					p.byKey[baseKey] = entry
				}
			}
		}
	}
	return p, nil
}

func (p *LocalMetadataProvider) Lookup(_ context.Context, rawID, oaID string) (SampleMetadata, bool, error) {
	if p == nil {
		return SampleMetadata{}, false, nil
	}
	for _, k := range candidateSampleLookupKeys(rawID, oaID) {
		if meta, ok := p.byKey[k]; ok {
			if meta.Species == "" && p.DefaultSpecies != "" {
				meta.Species = p.DefaultSpecies
			}
			return meta, true, nil
		}
	}
	if p.DefaultSpecies != "" {
		return SampleMetadata{
			SampleID:       rawID,
			OANormalizedID: oaID,
			Species:        p.DefaultSpecies,
			Source:         "local_default",
		}, true, nil
	}
	return SampleMetadata{}, false, nil
}

// YunzhunOAMetadataProvider reads sample/library metadata from Zhonghui's yunzhun-light-oa
// internal state endpoint (GET <baseURL>/api/state with x-yz-inner header).
// The snapshot is cached per provider instance so one scheduler tick makes at most one HTTP call.
type YunzhunOAMetadataProvider struct {
	BaseURL string
	Token   string
	Client  *http.Client

	mu     sync.Mutex
	loaded bool
	byLib  map[string]SampleMetadata
}

type oaStatePayload struct {
	Orders    []oaOrderItem              `json:"ORDERS"`
	Ord       map[string]oaOrdEnvelope   `json:"ORD"`
	Samples   []oaSampleItem             `json:"SAMPLES"`
	Libraries []oaLibraryItem            `json:"LIBRARIES"`
	Dissoc    map[string]oaDissocWrapper `json:"D"`
}

type oaOrderItem struct {
	ID     string `json:"id"`
	Client string `json:"client"`
	Name   string `json:"name"`
}

type oaOrdEnvelope struct {
	Order oaOrdDetail `json:"order"`
}

type oaOrdDetail struct {
	Species string `json:"species"`
	KitType string `json:"kittype"`
	Client  string `json:"client"`
}

type oaSampleItem struct {
	ID   string `json:"id"`
	OID  string `json:"oid"`
	Name string `json:"name"`
	No   string `json:"no"`
}

type oaLibraryItem struct {
	ID     string `json:"id"`
	SID    string `json:"sid"`
	OID    string `json:"oid"`
	No     string `json:"no"`
	Voided bool   `json:"voided"`
}

type oaDissocWrapper struct {
	Dissoc oaDissocDetail `json:"dissoc"`
}

type oaDissocDetail struct {
	Grade string `json:"grade"`
}

func NewYunzhunOAMetadataProvider(baseURL, token string, client *http.Client) *YunzhunOAMetadataProvider {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	return &YunzhunOAMetadataProvider{
		BaseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		Token:   strings.TrimSpace(token),
		Client:  client,
	}
}

func (p *YunzhunOAMetadataProvider) load(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.loaded {
		return nil
	}
	endpoint := p.BaseURL
	if !strings.HasSuffix(endpoint, "/api/state") {
		endpoint += "/api/state"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	if p.Token != "" {
		req.Header.Set("x-yz-inner", p.Token)
	}
	resp, err := p.Client.Do(req)
	if err != nil {
		return fmt.Errorf("fetch yunzhun-oa state: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("yunzhun-oa state HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	var payload oaStatePayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return fmt.Errorf("decode yunzhun-oa state: %w", err)
	}

	ordersByID := map[string]oaOrderItem{}
	for _, o := range payload.Orders {
		ordersByID[o.ID] = o
	}
	samplesByID := map[string]oaSampleItem{}
	for _, s := range payload.Samples {
		samplesByID[s.ID] = s
	}

	// Group non-voided sibling libraries by sample ID (sid) so multi-library orders expose ExpectedRoles.
	rolesBySID := map[string]map[string]bool{}
	for _, lib := range payload.Libraries {
		if lib.Voided || strings.TrimSpace(lib.No) == "" {
			continue
		}
		if info, ok := ParseSampleCode(lib.No); ok && lib.SID != "" {
			if rolesBySID[lib.SID] == nil {
				rolesBySID[lib.SID] = map[string]bool{}
			}
			rolesBySID[lib.SID][info.LibraryRole] = true
		}
	}

	index := make(map[string]SampleMetadata, len(payload.Libraries))
	for _, lib := range payload.Libraries {
		if lib.Voided || strings.TrimSpace(lib.No) == "" {
			continue
		}
		s := samplesByID[lib.SID]
		oid := lib.OID
		if oid == "" {
			oid = s.OID
		}
		ordEnv := payload.Ord[oid]
		orderItem := ordersByID[oid]
		clientName := strings.TrimSpace(ordEnv.Order.Client)
		if clientName == "" {
			clientName = strings.TrimSpace(orderItem.Client)
		}
		sampleName := strings.TrimSpace(s.Name)
		if sampleName == "" {
			sampleName = strings.TrimSpace(s.No)
		}
		var expectedRoles []string
		for role := range rolesBySID[lib.SID] {
			expectedRoles = append(expectedRoles, role)
		}
		sort.Strings(expectedRoles)

		grade := ""
		if d, ok := payload.Dissoc[lib.SID]; ok {
			grade = strings.ToUpper(strings.TrimSpace(d.Dissoc.Grade))
		}
		meta := SampleMetadata{
			SampleID:       strings.TrimSpace(lib.No),
			OANormalizedID: strings.TrimSpace(lib.No),
			Species:        NormalizeSpecies(ordEnv.Order.Species),
			KitType:        strings.TrimSpace(ordEnv.Order.KitType),
			ExpectedRoles:  expectedRoles,
			Grade:          grade,
			OrderID:        oid,
			ClientName:     clientName,
			SampleName:     sampleName,
			Source:         "yunzhun-oa",
		}
		index[strings.ToUpper(strings.TrimSpace(lib.No))] = meta
		if info, ok := ParseSampleCode(lib.No); ok {
			index[strings.ToUpper(info.OANormalizedID)] = meta
		}
	}
	p.byLib = index
	p.loaded = true
	return nil
}

func (p *YunzhunOAMetadataProvider) Lookup(ctx context.Context, rawID, oaID string) (SampleMetadata, bool, error) {
	if p == nil || p.BaseURL == "" {
		return SampleMetadata{}, false, nil
	}
	if err := p.load(ctx); err != nil {
		return SampleMetadata{}, false, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, key := range []string{oaID, rawID} {
		k := strings.ToUpper(strings.TrimSpace(key))
		if k == "" {
			continue
		}
		if meta, ok := p.byLib[k]; ok {
			return meta, true, nil
		}
	}
	return SampleMetadata{}, false, nil
}

// ChainedMetadataProvider merges metadata across providers in priority order (first provider wins
// non-empty fields, later providers backfill missing fields like species or expected_roles).
type ChainedMetadataProvider struct {
	Providers []MetadataProvider
}

func (c *ChainedMetadataProvider) Lookup(ctx context.Context, rawID, oaID string) (SampleMetadata, bool, error) {
	var merged SampleMetadata
	found := false
	var errs []error
	for _, p := range c.Providers {
		if p == nil {
			continue
		}
		m, ok, err := p.Lookup(ctx, rawID, oaID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !ok {
			continue
		}
		if !found {
			merged = m
			found = true
			continue
		}
		mergeSampleMetadata(&merged, m)
	}
	if !found && len(errs) > 0 {
		return SampleMetadata{}, false, errors.Join(errs...)
	}
	return merged, found, nil
}

func mergeSampleMetadata(dst *SampleMetadata, fallback SampleMetadata) {
	if dst.SampleID == "" {
		dst.SampleID = fallback.SampleID
	}
	if dst.OANormalizedID == "" {
		dst.OANormalizedID = fallback.OANormalizedID
	}
	if dst.Species == "" {
		dst.Species = fallback.Species
	}
	if dst.KitType == "" {
		dst.KitType = fallback.KitType
	}
	if len(dst.ExpectedRoles) == 0 && len(fallback.ExpectedRoles) > 0 {
		dst.ExpectedRoles = append([]string(nil), fallback.ExpectedRoles...)
	}
	if dst.Grade == "" {
		dst.Grade = fallback.Grade
	}
	if dst.ForceCells == 0 {
		dst.ForceCells = fallback.ForceCells
	}
	if dst.OrderID == "" {
		dst.OrderID = fallback.OrderID
	}
	if dst.ClientName == "" {
		dst.ClientName = fallback.ClientName
	}
	if dst.SampleName == "" {
		dst.SampleName = fallback.SampleName
	}
	if dst.PipelineOverride == "" {
		dst.PipelineOverride = fallback.PipelineOverride
	}
	if dst.CustomTranscriptome == "" {
		dst.CustomTranscriptome = fallback.CustomTranscriptome
	}
	if dst.CustomVDJRef == "" {
		dst.CustomVDJRef = fallback.CustomVDJRef
	}
	if dst.CustomFeatureRef == "" {
		dst.CustomFeatureRef = fallback.CustomFeatureRef
	}
	if dst.CustomProbeSet == "" {
		dst.CustomProbeSet = fallback.CustomProbeSet
	}
	if len(dst.FlexSamples) == 0 && len(fallback.FlexSamples) > 0 {
		dst.FlexSamples = append([]FlexSubSample(nil), fallback.FlexSamples...)
	}
}

// ShimoTableMetadataProvider loads sample species/project info from Yunzhun's Shimo master
// project spreadsheet 《云珠广州项目表（新）》 (exported .xlsx, single-tab .xlsx/.tsv/.csv, or
// TSV rows copied and pasted directly via the monitor web dashboard).
type ShimoTableMetadataProvider struct {
	byKey map[string]SampleMetadata
}

var shimoBareMGIRe = regexp.MustCompile(`(?i)^MGI\d{1,6}$`)

func LoadShimoTableMetadataProvider(filename string) (*ShimoTableMetadataProvider, error) {
	b, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}
	return ParseShimoTableBytes(filename, b)
}

func ParseShimoTableBytes(filename string, data []byte) (*ShimoTableMetadataProvider, error) {
	ext := strings.ToLower(filepath.Ext(filename))
	p := &ShimoTableMetadataProvider{byKey: map[string]SampleMetadata{}}
	if ext == ".xlsx" || (len(data) >= 4 && data[0] == 'P' && data[1] == 'K') {
		namedSheets, err := parseNamedXLSXSheets(data)
		if err != nil {
			return nil, fmt.Errorf("parse shimo xlsx %s: %w", filename, err)
		}
		for _, ns := range namedSheets {
			p.ingestTableRows(ns.Name, ns.Rows)
		}
		return p, nil
	}
	text := string(bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF}))
	sep := "\t"
	if !strings.Contains(text, "\t") && strings.Contains(text, ",") {
		sep = ","
	}
	rows := parseDelimitedRowsPreserveBlanks(text, sep)
	p.ingestTableRows("shimo-tsv", rows)
	return p, nil
}

func (p *ShimoTableMetadataProvider) Count() int {
	if p == nil {
		return 0
	}
	return len(p.byKey)
}

func (p *ShimoTableMetadataProvider) Lookup(_ context.Context, rawID, oaID string) (SampleMetadata, bool, error) {
	if p == nil || len(p.byKey) == 0 {
		return SampleMetadata{}, false, nil
	}
	for _, k := range candidateSampleLookupKeys(rawID, oaID) {
		if meta, ok := p.byKey[k]; ok {
			return meta, true, nil
		}
	}
	return SampleMetadata{}, false, nil
}

func (p *ShimoTableMetadataProvider) ingestTableRows(sheetName string, rows [][]string) {
	idCol, speciesCol, clientCol, nameCol, kitCol, rolesCol, flexCol := -1, -1, -1, -1, -1, -1, -1
	flexParentCol, flexSubCol, flexProbeCol := -1, -1, -1
	inFlexDetailMode := false

	for _, row := range rows {
		if len(row) == 0 {
			continue
		}
		// 1. Check for dedicated 《Flex混样明细》 header: "样本编号 | 子样本名称(或关联消化样本) | 关联探针(或标签)"
		fPar, fSub, fPrb := detectShimoFlexDetailHeaderCols(row)
		if fPar >= 0 && fSub >= 0 && fPrb >= 0 {
			flexParentCol, flexSubCol, flexProbeCol = fPar, fSub, fPrb
			inFlexDetailMode = true
			continue
		}
		// 2. Check for standard project sheet header (supports concatenated multi-tab TSV pastes too).
		hID, hSp, hCl, hNm, hKt, hRl, hFx := detectShimoHeaderCols(row)
		if hID >= 0 && hSp >= 0 {
			idCol, speciesCol, clientCol, nameCol, kitCol, rolesCol, flexCol = hID, hSp, hCl, hNm, hKt, hRl, hFx
			inFlexDetailMode = false
			continue
		}

		if inFlexDetailMode {
			var parentCode, subName, rawProbe string
			if flexParentCol < len(row) {
				parentCode = strings.TrimSpace(row[flexParentCol])
			}
			if flexSubCol < len(row) {
				subName = strings.TrimSpace(row[flexSubCol])
			}
			if flexProbeCol < len(row) {
				rawProbe = strings.TrimSpace(row[flexProbeCol])
			}
			if parentCode == "" || subName == "" || rawProbe == "" {
				continue
			}
			bc, err := NormalizeFlexProbeBarcodeIDs(rawProbe)
			if err != nil {
				continue
			}
			subID := SanitizeFlexSubSampleID(subName)
			if subID == "" {
				continue
			}
			inferredSp := inferSpeciesFromFlexProbeLabel(rawProbe)
			p.appendFlexDetailRow(parentCode, sheetName, inferredSp, FlexSubSample{
				SampleID:        subID,
				OriginalName:    subName,
				ProbeBarcodeIDs: bc,
			})
			continue
		}

		var rawCode, rawSpecies, client, sampleName, kit, rawRoles, rawFlex string
		if idCol >= 0 && speciesCol >= 0 {
			if idCol < len(row) {
				rawCode = strings.TrimSpace(row[idCol])
			}
			if speciesCol < len(row) {
				rawSpecies = strings.TrimSpace(row[speciesCol])
			}
			if clientCol >= 0 && clientCol < len(row) {
				client = strings.TrimSpace(row[clientCol])
			}
			if nameCol >= 0 && nameCol < len(row) {
				sampleName = strings.TrimSpace(row[nameCol])
			}
			if kitCol >= 0 && kitCol < len(row) {
				kit = strings.TrimSpace(row[kitCol])
			}
			if rolesCol >= 0 && rolesCol < len(row) {
				rawRoles = strings.TrimSpace(row[rolesCol])
			}
			if flexCol >= 0 && flexCol < len(row) {
				rawFlex = strings.TrimSpace(row[flexCol])
			}
		} else {
			// Headerless paste fallback: e.g. "FX486\t小鼠" or full Shimo row without copied header.
			rawCode, rawSpecies = guessShimoCodeAndSpecies(row)
		}
		rawCode = strings.TrimSpace(rawCode)
		rawSpecies = strings.TrimSpace(rawSpecies)
		if rawCode == "" || rawSpecies == "" {
			continue
		}
		expectedRoles := parseExpectedRolesList(rawRoles)
		if len(expectedRoles) == 0 {
			expectedRoles = inferExpectedRolesFromShimoKitType(kit)
		}
		flexSamples, _ := ParseCompactFlexSamplesSpec(rawFlex)
		pipeOverride := ""
		if len(flexSamples) > 0 {
			pipeOverride = pipelineCellRangerFlexV9
		}
		meta := SampleMetadata{
			SampleID:         rawCode,
			Species:          NormalizeSpecies(rawSpecies),
			KitType:          kit,
			ExpectedRoles:    expectedRoles,
			ClientName:       client,
			SampleName:       sampleName,
			PipelineOverride: pipeOverride,
			FlexSamples:      flexSamples,
			Source:           "shimo:" + sheetName,
		}
		p.storeEntry(rawCode, meta)
	}
}

func (p *ShimoTableMetadataProvider) appendFlexDetailRow(code, sheetName, inferredSpecies string, sub FlexSubSample) {
	key := strings.ToUpper(strings.TrimSpace(code))
	if key == "" {
		return
	}
	prev, exists := p.byKey[key]
	if !exists {
		prev = SampleMetadata{
			SampleID: strings.TrimSpace(code),
			Species:  inferredSpecies,
			KitType:  "Flex文库",
			Source:   "shimo:" + sheetName,
		}
	} else if prev.Species == "" && inferredSpecies != "" {
		prev.Species = inferredSpecies
	}
	if prev.KitType == "" {
		prev.KitType = "Flex文库"
	}
	combined := append(append([]FlexSubSample(nil), prev.FlexSamples...), sub)
	if norm, err := NormalizeAndValidateFlexSamples(combined); err == nil {
		prev.FlexSamples = norm
		if prev.PipelineOverride == "" {
			prev.PipelineOverride = pipelineCellRangerFlexV9
		}
	}
	p.byKey[key] = prev
}

func (p *ShimoTableMetadataProvider) storeEntry(code string, meta SampleMetadata) {
	key := strings.ToUpper(strings.TrimSpace(code))
	if key == "" {
		return
	}
	keys := []string{key}
	if info, ok := ParseSampleCode(code); ok {
		if info.LibraryRole != "" && info.LibraryRole != "flex" {
			meta.ExpectedRoles = mergeUniqueSortedRoles(meta.ExpectedRoles, []string{info.LibraryRole})
		}
		for _, extra := range []string{strings.ToUpper(info.OANormalizedID), strings.ToUpper(info.ShimoBaseID())} {
			if extra != "" && extra != key {
				keys = append(keys, extra)
			}
		}
	}
	for _, k := range keys {
		if prev, exists := p.byKey[k]; exists {
			merged := meta
			// Fail-closed if two rows for the same Shimo base ID report conflicting species.
			if prev.Species == "" || (merged.Species != "" && prev.Species != merged.Species) {
				merged.Species = ""
			}
			merged.ExpectedRoles = mergeUniqueSortedRoles(prev.ExpectedRoles, merged.ExpectedRoles)
			if merged.KitType == "" {
				merged.KitType = prev.KitType
			}
			if merged.ClientName == "" {
				merged.ClientName = prev.ClientName
			}
			if merged.SampleName == "" {
				merged.SampleName = prev.SampleName
			}
			if len(merged.FlexSamples) == 0 && len(prev.FlexSamples) > 0 {
				merged.FlexSamples = append([]FlexSubSample(nil), prev.FlexSamples...)
			}
			if merged.PipelineOverride == "" && prev.PipelineOverride != "" {
				merged.PipelineOverride = prev.PipelineOverride
			}
			if len(merged.FlexSamples) > 0 && merged.PipelineOverride == "" {
				merged.PipelineOverride = pipelineCellRangerFlexV9
			}
			p.byKey[k] = merged
		} else {
			p.byKey[k] = meta
		}
	}
}

func parseExpectedRolesList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var roles []string
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == '+' || r == '|' || r == ' '
	}) {
		t := strings.ToLower(strings.TrimSpace(part))
		switch t {
		case "gex", "tcr", "bcr", "protein", "crispr", "atac", "multiome_gex", "multiome_atac", "huada_cdna", "huada_oligo":
			roles = append(roles, t)
		}
	}
	return mergeUniqueSortedRoles(nil, roles)
}

var (
	shimoKitTBRe      = regexp.MustCompile(`(?i)(\+TB\b|\+BT\b|\+T\+B\b|\+B\+T\b)`)
	shimoKitTCRRe     = regexp.MustCompile(`(?i)(\+T(?:CR)?(?:\b|\+)|(?:\b|[+/])TCR\b)`)
	shimoKitBCRRe     = regexp.MustCompile(`(?i)(\+B(?:CR)?(?:\b|\+)|(?:\b|[+/])BCR\b)`)
	shimoKitProteinRe = regexp.MustCompile(`(?i)(蛋白|标签|hashtag|protein|cite)`)
	shimoKitCRISPRRe  = regexp.MustCompile(`(?i)(crispr)`)
)

// inferExpectedRolesFromShimoKitType derives multi-library roles from Shimo 5' kit notations
// such as "GEM-X+TB", "GEM-X+T", "GEM-X 5'+B+蛋白", "GEMX 5'+标签", ensuring early-arriving GEX
// waits when paired VDJ / protein / hashtag libraries come off the sequencer in a later batch.
func inferExpectedRolesFromShimoKitType(kit string) []string {
	k := strings.TrimSpace(kit)
	if k == "" {
		return nil
	}
	hasT := shimoKitTBRe.MatchString(k) || shimoKitTCRRe.MatchString(k)
	hasB := shimoKitTBRe.MatchString(k) || shimoKitBCRRe.MatchString(k)
	hasP := shimoKitProteinRe.MatchString(k)
	hasC := shimoKitCRISPRRe.MatchString(k)
	if !hasT && !hasB && !hasP && !hasC {
		return nil
	}
	roles := []string{"gex"}
	if hasB {
		roles = append(roles, "bcr")
	}
	if hasC {
		roles = append(roles, "crispr")
	}
	if hasP {
		roles = append(roles, "protein")
	}
	if hasT {
		roles = append(roles, "tcr")
	}
	sort.Strings(roles)
	return roles
}

func mergeUniqueSortedRoles(a, b []string) []string {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, list := range [][]string{a, b} {
		for _, r := range list {
			r = strings.TrimSpace(r)
			if r != "" && !seen[r] {
				seen[r] = true
				out = append(out, r)
			}
		}
	}
	sort.Strings(out)
	return out
}

func detectShimoHeaderCols(row []string) (idCol, speciesCol, clientCol, nameCol, kitCol, rolesCol, flexCol int) {
	idCol, speciesCol, clientCol, nameCol, kitCol, rolesCol, flexCol = -1, -1, -1, -1, -1, -1, -1
	for i, cell := range row {
		h := strings.ToLower(strings.TrimSpace(cell))
		switch h {
		case "测序标号", "测序编号", "文库编号", "文库名称", "样本编号", "样品编号", "sample_id", "sampleid", "sample":
			if idCol < 0 {
				idCol = i
			}
		case "物种名称", "物种", "样本物种", "species":
			if speciesCol < 0 {
				speciesCol = i
			}
		case "客户单位", "客户名称", "客户姓名", "客户", "送样单位", "client":
			if clientCol < 0 {
				clientCol = i
			}
		case "样品名称", "样本名称", "sample_name":
			if nameCol < 0 {
				nameCol = i
			}
		case "建库类型", "产品类型", "项目类型", "kit_type":
			if kitCol < 0 {
				kitCol = i
			}
		case "预期文库", "expected_roles":
			if rolesCol < 0 {
				rolesCol = i
			}
		case "flex子样本", "flex混样明细", "flex_samples":
			if flexCol < 0 {
				flexCol = i
			}
		}
	}
	return
}

func detectShimoFlexDetailHeaderCols(row []string) (parentCol, subNameCol, probeCol int) {
	parentCol, subNameCol, probeCol = -1, -1, -1
	subFallbackCol := -1
	probeFallbackCol := -1
	for i, cell := range row {
		h := strings.ToLower(strings.TrimSpace(cell))
		switch h {
		case "样本编号", "样品编号", "文库编号", "文库名称", "测序标号", "测序编号", "library_id", "parent_sample_id":
			if parentCol < 0 {
				parentCol = i
			}
		case "子样本名称", "子样品名称", "sub_sample_name", "subsample_name":
			if subNameCol < 0 {
				subNameCol = i
			}
		case "关联消化样本", "消化样本":
			if subFallbackCol < 0 {
				subFallbackCol = i
			}
		case "关联探针", "探针名称", "探针编号", "probe_barcode_ids", "probe_barcode":
			if probeCol < 0 {
				probeCol = i
			}
		case "标签":
			if probeFallbackCol < 0 {
				probeFallbackCol = i
			}
		}
	}
	if subNameCol < 0 {
		subNameCol = subFallbackCol
	}
	if probeCol < 0 {
		probeCol = probeFallbackCol
	}
	return
}

func isFlexKitType(kit string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(kit)), "flex")
}

func inferSpeciesFromFlexProbeLabel(rawProbe string) string {
	s := strings.TrimSpace(rawProbe)
	switch {
	case strings.Contains(s, "小鼠") || strings.Contains(strings.ToLower(s), "mouse"):
		return "Mus_musculus"
	case strings.Contains(s, "人") || strings.Contains(strings.ToLower(s), "human"):
		return "Homo_sapiens"
	default:
		return ""
	}
}

var (
	flexInvalidCharsRe   = regexp.MustCompile(`[^A-Za-z0-9_-]+`)
	flexMultiUnderscore  = regexp.MustCompile(`_+`)
	flexProbeBarcodeToken = regexp.MustCompile(`(?i)(BC|AB)0*([1-9]|1[0-6])(?:\b|$)`)
)

// SanitizeFlexSubSampleID converts human-entered sub-sample names (e.g. "①NO-S+sham") into
// strict Cell Ranger 9 [samples] sample_id identifiers ("1_NO-S_sham") containing only [A-Za-z0-9_-].
func SanitizeFlexSubSampleID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= '\u2460' && r <= '\u2473': // ①..⑳
			fmt.Fprintf(&b, "%d_", int(r-'\u2460')+1)
		case r >= '\u2474' && r <= '\u2487': // ⑴..⒇
			fmt.Fprintf(&b, "%d_", int(r-'\u2474')+1)
		case r >= '\u3251' && r <= '\u325f': // ㉑..㉟
			fmt.Fprintf(&b, "%d_", int(r-'\u3251')+21)
		case r >= '\u32b1' && r <= '\u32bf': // ㊱..㊿
			fmt.Fprintf(&b, "%d_", int(r-'\u32b1')+36)
		case r >= '０' && r <= '９':
			b.WriteRune('0' + (r - '０'))
		case r >= 'Ａ' && r <= 'Ｚ':
			b.WriteRune('A' + (r - 'Ａ'))
		case r >= 'ａ' && r <= 'ｚ':
			b.WriteRune('a' + (r - 'ａ'))
		case r == '－' || r == '–' || r == '—':
			b.WriteByte('-')
		case (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	cleaned := flexInvalidCharsRe.ReplaceAllString(b.String(), "_")
	cleaned = flexMultiUnderscore.ReplaceAllString(cleaned, "_")
	cleaned = strings.Trim(cleaned, "_")
	if len(cleaned) > 60 {
		cleaned = strings.Trim(cleaned[:60], "_")
	}
	return cleaned
}

// NormalizeFlexProbeBarcodeIDs extracts canonical 10x Flex probe barcode IDs (e.g. "小鼠BC002" -> "BC002",
// "小鼠BC001|小鼠BC002" -> "BC001|BC002"). Fails closed if no valid BC001..BC016 / AB001..AB016 token is present.
func NormalizeFlexProbeBarcodeIDs(raw string) (string, error) {
	matches := flexProbeBarcodeToken.FindAllStringSubmatch(strings.TrimSpace(raw), -1)
	if len(matches) == 0 {
		return "", fmt.Errorf("invalid Flex probe barcode %q (expected BC001..BC016)", raw)
	}
	seen := map[string]bool{}
	var out []string
	for _, m := range matches {
		num, err := strconv.Atoi(m[2])
		if err != nil || num < 1 || num > 16 {
			return "", fmt.Errorf("out-of-range Flex probe barcode %q", raw)
		}
		tok := fmt.Sprintf("%s%03d", strings.ToUpper(m[1]), num)
		if !seen[tok] {
			seen[tok] = true
			out = append(out, tok)
		}
	}
	return strings.Join(out, "|"), nil
}

// NormalizeAndValidateFlexSamples sanitizes sub-sample IDs, normalizes BC001..BC016 tags,
// and fails closed on empty names, duplicate sub-sample IDs, or conflicting probe barcode assignments.
func NormalizeAndValidateFlexSamples(items []FlexSubSample) ([]FlexSubSample, error) {
	if len(items) == 0 {
		return nil, errors.New("flex_samples is empty")
	}
	usedIDs := map[string]string{}
	usedBCs := map[string]string{}
	out := make([]FlexSubSample, 0, len(items))
	for idx, it := range items {
		orig := strings.TrimSpace(it.OriginalName)
		seed := strings.TrimSpace(it.SampleID)
		if seed == "" {
			seed = orig
		}
		if orig == "" {
			orig = seed
		}
		cleanID := SanitizeFlexSubSampleID(seed)
		if cleanID == "" {
			return nil, fmt.Errorf("flex sub-sample #%d (%q) becomes empty after ASCII sanitization", idx+1, orig)
		}
		bcNorm, err := NormalizeFlexProbeBarcodeIDs(it.ProbeBarcodeIDs)
		if err != nil {
			return nil, fmt.Errorf("flex sub-sample %q: %w", orig, err)
		}
		keyID := strings.ToLower(cleanID)
		if prevBC, dup := usedIDs[keyID]; dup {
			if prevBC == bcNorm {
				// Idempotent exact duplicate row: skip silently.
				continue
			}
			return nil, fmt.Errorf("duplicate sanitized Flex sample_id %q (%s vs %s)", cleanID, prevBC, bcNorm)
		}
		for _, singleBC := range strings.Split(bcNorm, "|") {
			if owner, taken := usedBCs[singleBC]; taken {
				return nil, fmt.Errorf("duplicate Flex probe barcode %s assigned to both %q and %q", singleBC, owner, cleanID)
			}
			usedBCs[singleBC] = cleanID
		}
		usedIDs[keyID] = bcNorm
		out = append(out, FlexSubSample{
			SampleID:        cleanID,
			OriginalName:    orig,
			ProbeBarcodeIDs: bcNorm,
		})
	}
	return out, nil
}

// ParseCompactFlexSamplesSpec parses compact semicolon-delimited specs stored in shimo_species.tsv,
// e.g. "①NO-S+sham:小鼠BC002;②SAR+sham:小鼠BC006".
func ParseCompactFlexSamplesSpec(spec string) ([]FlexSubSample, error) {
	s := strings.TrimSpace(spec)
	if s == "" {
		return nil, nil
	}
	var rawItems []FlexSubSample
	for _, entry := range strings.Split(s, ";") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		idx := strings.LastIndex(entry, ":")
		if idx <= 0 || idx >= len(entry)-1 {
			return nil, fmt.Errorf("invalid compact flex_samples entry %q (expected Name:BC00X)", entry)
		}
		namePart := strings.TrimSpace(entry[:idx])
		bcPart := strings.TrimSpace(entry[idx+1:])
		rawItems = append(rawItems, FlexSubSample{
			OriginalName:    namePart,
			ProbeBarcodeIDs: bcPart,
		})
	}
	if len(rawItems) == 0 {
		return nil, nil
	}
	return NormalizeAndValidateFlexSamples(rawItems)
}

func isRecognizedKnownSpeciesToken(s string) bool {
	t := strings.ToLower(strings.TrimSpace(s))
	switch t {
	case "人", "人类", "human", "homo_sapiens", "homo sapiens", "grch38", "hg38",
		"鼠", "小鼠", "mouse", "mus_musculus", "mus musculus", "mm10", "grcm38",
		"大鼠", "rat", "rattus_norvegicus",
		"斑马鱼", "zebrafish", "danio_rerio",
		"猪", "pig", "sus_scrofa",
		"食蟹猴", "猴", "恒河猴", "macaca_fascicularis", "macaca_mulatta":
		return true
	default:
		return false
	}
}

func guessShimoCodeAndSpecies(row []string) (string, string) {
	if len(row) == 2 {
		c0, c1 := strings.TrimSpace(row[0]), strings.TrimSpace(row[1])
		if c0 != "" && c1 != "" {
			if _, ok := ParseSampleCode(c0); ok || shimoBareMGIRe.MatchString(c0) || candidateCodeRe.MatchString(c0) {
				return c0, c1
			}
		}
	}
	var code, sp string
	for _, cell := range row {
		c := strings.TrimSpace(cell)
		if c == "" {
			continue
		}
		if code == "" {
			if _, ok := ParseSampleCode(c); ok || shimoBareMGIRe.MatchString(c) {
				code = c
				continue
			}
		}
		if sp == "" && isRecognizedKnownSpeciesToken(c) {
			sp = c
		}
	}
	return code, sp
}

func parseDelimitedRowsPreserveBlanks(text, sep string) [][]string {
	var rows [][]string
	for _, rawLine := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(rawLine) == "" {
			continue
		}
		cols := strings.Split(rawLine, sep)
		for i := range cols {
			cols[i] = strings.TrimSpace(cols[i])
		}
		rows = append(rows, cols)
	}
	return rows
}

type namedXLSXSheet struct {
	Name string
	Rows [][]string
}

func parseNamedXLSXSheets(data []byte) ([]namedXLSXSheet, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	files := map[string]*zip.File{}
	for _, f := range zr.File {
		files[f.Name] = f
	}
	var sst []string
	if sf := files["xl/sharedStrings.xml"]; sf != nil {
		if rc, err := sf.Open(); err == nil {
			sst = decodeSharedStrings(rc)
			rc.Close()
		}
	}
	relTarget := map[string]string{}
	if rf := files["xl/_rels/workbook.xml.rels"]; rf != nil {
		if rc, err := rf.Open(); err == nil {
			type relDoc struct {
				Rels []struct {
					ID     string `xml:"Id,attr"`
					Target string `xml:"Target,attr"`
				} `xml:"Relationship"`
			}
			var rd relDoc
			if xml.NewDecoder(rc).Decode(&rd) == nil {
				for _, r := range rd.Rels {
					tgt := strings.TrimPrefix(r.Target, "/")
					if !strings.HasPrefix(tgt, "xl/") {
						tgt = path.Join("xl", tgt)
					}
					relTarget[r.ID] = tgt
				}
			}
			rc.Close()
		}
	}
	type sheetEntry struct {
		name string
		path string
	}
	var ordered []sheetEntry
	if wf := files["xl/workbook.xml"]; wf != nil {
		if rc, err := wf.Open(); err == nil {
			type wbDoc struct {
				Sheets []struct {
					Name string `xml:"name,attr"`
					RID  string `xml:"http://schemas.openxmlformats.org/officeDocument/2006/relationships id,attr"`
				} `xml:"sheets>sheet"`
			}
			var wb wbDoc
			if xml.NewDecoder(rc).Decode(&wb) == nil {
				for _, s := range wb.Sheets {
					if p := relTarget[s.RID]; p != "" && files[p] != nil {
						ordered = append(ordered, sheetEntry{name: s.Name, path: p})
					}
				}
			}
			rc.Close()
		}
	}
	if len(ordered) == 0 {
		var names []string
		for name := range files {
			if strings.HasPrefix(name, "xl/worksheets/sheet") && strings.HasSuffix(name, ".xml") {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		for _, n := range names {
			ordered = append(ordered, sheetEntry{name: path.Base(n), path: n})
		}
	}
	var out []namedXLSXSheet
	for _, se := range ordered {
		rc, err := files[se.path].Open()
		if err != nil {
			continue
		}
		rows := decodeSheetRowsSparse(rc, sst)
		rc.Close()
		if len(rows) > 0 {
			out = append(out, namedXLSXSheet{Name: se.name, Rows: rows})
		}
	}
	return out, nil
}

func excelColIndex(cellRef string) int {
	col := 0
	found := false
	for i := 0; i < len(cellRef); i++ {
		ch := cellRef[i]
		if ch >= 'A' && ch <= 'Z' {
			col = col*26 + int(ch-'A'+1)
			found = true
		} else if ch >= 'a' && ch <= 'z' {
			col = col*26 + int(ch-'a'+1)
			found = true
		} else {
			break
		}
	}
	if !found || col <= 0 || col > 512 {
		return -1
	}
	return col - 1
}

// decodeSheetRowsSparse preserves column indices using the cell coordinate attribute `r="K3162"`
// so sparse Excel rows with omitted blank cells never shift columns left.
func decodeSheetRowsSparse(r io.Reader, sst []string) [][]string {
	type cell struct {
		Ref  string `xml:"r,attr"`
		Type string `xml:"t,attr"`
		V    string `xml:"v"`
		IS   struct {
			T string `xml:"t"`
		} `xml:"is"`
	}
	type row struct {
		Cells []cell `xml:"c"`
	}
	type worksheet struct {
		Rows []row `xml:"sheetData>row"`
	}
	var ws worksheet
	if err := xml.NewDecoder(r).Decode(&ws); err != nil {
		return nil
	}
	var out [][]string
	for _, rw := range ws.Rows {
		if len(rw.Cells) == 0 {
			continue
		}
		var vals []string
		nextIdx := 0
		for _, c := range rw.Cells {
			idx := excelColIndex(c.Ref)
			if idx < 0 {
				idx = nextIdx
			}
			for len(vals) <= idx {
				vals = append(vals, "")
			}
			val := ""
			switch c.Type {
			case "s":
				if sIdx, err := strconv.Atoi(strings.TrimSpace(c.V)); err == nil && sIdx >= 0 && sIdx < len(sst) {
					val = sst[sIdx]
				}
			case "inlineStr":
				val = c.IS.T
			default:
				val = c.V
			}
			vals[idx] = strings.TrimSpace(val)
			nextIdx = idx + 1
		}
		out = append(out, vals)
	}
	return out
}
