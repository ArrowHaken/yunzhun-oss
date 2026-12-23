package main

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Attachment stores a bounded email attachment for QC report / sample table extraction.
type Attachment struct {
	Filename    string
	ContentType string
	Data        []byte
}

// RuntimeCreds holds transient credentials extracted from email (e.g. Xingyuan OBS AK/SK,
// Haplox rayfile-c user/token). Never serialized to tasks.json.
type RuntimeCreds struct {
	OBSAccessKey string `json:"-"`
	OBSSecretKey string `json:"-"`
	OBSEndpoint  string `json:"-"`
	RayHost      string `json:"-"`
	RayPort      int    `json:"-"`
	RayUser      string `json:"-"`
	RayPassword  string `json:"-"`
	RayRemoteDir string `json:"-"`
}

// MailMetadata holds structured business metadata parsed from a delivery email and its attachments.
type MailMetadata struct {
	OrigSenderDomain string                  `json:"orig_sender_domain,omitempty"`
	EstimatedGB      float64                 `json:"estimated_gb,omitempty"`
	DeclaredCount    int                     `json:"declared_sample_count,omitempty"`
	IsSupplement     bool                    `json:"is_supplement,omitempty"`
	Samples          []SampleCodeInfo        `json:"samples,omitempty"`
	UnknownSamples   []string                `json:"unknown_samples,omitempty"`
	Creds            map[string]RuntimeCreds `json:"-"` // keyed by normalized address
}

var (
	// Forwarded wrapper delimiter (e.g. QQ Mail / Exmail forwarding a vendor mail to our inbox).
	forwardHeaderRe = regexp.MustCompile(`(?im)^[ \t]*-{3,}\s*(?:转发的邮件信息|原始邮件|Forwarded message|Original Message)\s*-{3,}[ \t]*$`)
	// Nested quoted reply block inside an email (e.g. Haplox replying on an older delivery mail).
	// Matches blocks starting with "发件人：..." followed within 6 lines by "发送时间："/"日期：" and "主题：".
	replyFromLineRe    = regexp.MustCompile(`(?m)^[ \t]*(?:发件人|From)\s*[:：]`)
	replyTimeLineRe    = regexp.MustCompile(`(?m)^[ \t]*(?:发送时间|日期|Date|Sent)\s*[:：]`)
	replySubjectLineRe = regexp.MustCompile(`(?m)^[ \t]*(?:主题|Subject)\s*[:：]`)
	emailAddrRe        = regexp.MustCompile(`([A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,})`)

	// Estimated size extractors.
	novogeneSizeRe   = regexp.MustCompile(`交付文件总大小\s*[:：]\s*([0-9]+(?:\.[0-9]+)?)\s*(?:G|GB|GiB)?`)
	haploxSizeRe     = regexp.MustCompile(`目录大小\s*[:：]\s*([0-9]+(?:\.[0-9]+)?)\s*(T|TB|G|GB|M|MB)`)
	novogeneCntRe    = regexp.MustCompile(`样品个数\s*[:：]\s*(\d+)`)
	novogeneNamesRe  = regexp.MustCompile(`样品名称\s*[:：]\s*([^\r\n]+)`)
	candidateCodeRe  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_\-]{2,31}$`)

	// Xingyuan OBS credentials in body.
	obsAKRe = regexp.MustCompile(`Access\s*Key\s*Id\s*[:：]\s*([A-Za-z0-9]{10,64})`)
	obsSKRe = regexp.MustCompile(`Secret\s*Access\s*Key\s*[:：]\s*([A-Za-z0-9/+_=.\-]{16,128})`)
	obsEPRe = regexp.MustCompile(`(?i)\b(obs\.[a-z0-9\-]+\.myhuaweicloud\.com)\b`)

	// Haplox rayfile-c command line extractor (strict structured parameter parsing; NEVER shell-eval).
	rayfileCmdRe = regexp.MustCompile(`(?m)rayfile-c\s+[^\r\n]+`)
)

// activeMailText strips nested historical reply quotes while preserving a top-level
// single forwarded delivery message (like Lin Xianwei forwarding a vendor notice).
func activeMailText(text string) (active string, origSenderDomain string) {
	norm := strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	// Handle top-level forwarded wrapper: keep the forwarded body after the wrapper header,
	// and extract the original sender domain from its header lines.
	if loc := forwardHeaderRe.FindStringIndex(norm); loc != nil {
		after := norm[loc[1]:]
		origSenderDomain = extractHeaderFromDomain(after)
		// Strip the immediate forwarded header block (up to the first blank line after Subject:)
		// before scanning for any nested historical reply headers below it.
		bodyStart := skipImmediateHeaderBlock(after)
		prefix := after[:bodyStart]
		rest := cutNestedQuotedReply(after[bodyStart:])
		return strings.TrimSpace(norm[:loc[0]] + "\n" + prefix + rest), origSenderDomain
	}
	return strings.TrimSpace(cutNestedQuotedReply(norm)), ""
}

func extractHeaderFromDomain(s string) string {
	lines := strings.Split(s, "\n")
	checked := 0
	for _, line := range lines {
		t := strings.TrimSpace(html.UnescapeString(line))
		if t == "" {
			continue
		}
		checked++
		if checked > 15 {
			break
		}
		if replyFromLineRe.MatchString(t) {
			if m := emailAddrRe.FindStringSubmatch(t); len(m) == 2 {
				if i := strings.LastIndex(m[1], "@"); i >= 0 {
					return strings.ToLower(strings.TrimSuffix(m[1][i+1:], "."))
				}
			}
		}
	}
	return ""
}

func skipImmediateHeaderBlock(s string) int {
	lines := strings.Split(s, "\n")
	pos := 0
	seenHeader := false
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if replyFromLineRe.MatchString(t) || replyTimeLineRe.MatchString(t) || replySubjectLineRe.MatchString(t) ||
			strings.HasPrefix(t, "收件人") || strings.HasPrefix(t, "抄送") {
			seenHeader = true
		}
		pos += len(line) + 1
		if seenHeader && replySubjectLineRe.MatchString(t) {
			if pos > len(s) {
				return len(s)
			}
			return pos
		}
		if i > 20 {
			break
		}
	}
	return 0
}

// cutNestedQuotedReply finds a nested reply header block (From + Date/Time + Subject within ~10 lines)
// after real active message body text has started and truncates everything from that quote boundary onward.
// When the header block is at the very top of the body (only preceded by whitespace, e.g. Foxmail forwards
// without a "--- 原始邮件 ---" banner), it is preserved as the top-level forwarded message itself.
func cutNestedQuotedReply(s string) string {
	lines := strings.Split(s, "\n")
	offset := 0
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		t := strings.TrimSpace(strings.ReplaceAll(html.UnescapeString(line), "\u00a0", " "))
		if replyFromLineRe.MatchString(t) {
			// Look ahead up to 12 non-empty lines for both time/date and subject lines.
			hasTime, hasSubj := false, false
			subjIdx := i
			nonEmpty := 0
			for j := i + 1; j < len(lines) && nonEmpty < 12; j++ {
				lt := strings.TrimSpace(strings.ReplaceAll(html.UnescapeString(lines[j]), "\u00a0", " "))
				if lt == "" {
					continue
				}
				nonEmpty++
				if replyTimeLineRe.MatchString(lt) {
					hasTime = true
				}
				if replySubjectLineRe.MatchString(lt) {
					hasSubj = true
					subjIdx = j
				}
			}
			if hasTime && hasSubj {
				before := strings.TrimSpace(strings.ReplaceAll(html.UnescapeString(s[:offset]), "\u00a0", " "))
				if before == "" {
					// Top-level Foxmail forward header with no preceding message text: advance past Subject line!
					for k := i; k <= subjIdx; k++ {
						offset += len(lines[k]) + 1
					}
					i = subjIdx
					continue
				}
				return strings.TrimSpace(s[:offset])
			}
		}
		offset += len(line) + 1
	}
	return s
}

// activeMailEvidence returns the active (non-quoted) textual evidence of a Mail.
func activeMailEvidence(m *Mail) (string, string) {
	// Prefer BodyText (which already incorporates htmlEvidence in parseBody); fallback to BodyHTML if BodyText is empty.
	raw := m.BodyText
	if strings.TrimSpace(raw) == "" && m.BodyHTML != "" {
		raw = htmlEvidence(m.BodyHTML)
	}
	activeBody, origDomain := activeMailText(html.UnescapeString(raw))
	return html.UnescapeString(m.Subject) + "\n" + activeBody, origDomain
}

// RayfileDownload holds strictly validated parameters extracted from a Haplox rayfile-c line.
type RayfileDownload struct {
	Host       string
	Port       int
	User       string
	Password   string
	RemotePath string
	Canonical  string // rayfile://<host>:<port><remote_path>
}

var (
	safeHostRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.\-]{1,252}$`)
	safeUserRe = regexp.MustCompile(`^[A-Za-z0-9._\-]{1,64}$`)
	safePassRe = regexp.MustCompile(`^[A-Za-z0-9._\-+=/!@#%^&*]{4,128}$`)
)

// ExtractRayfileDownloads parses Haplox rayfile-c commands safely into structured parameters.
func ExtractRayfileDownloads(text string) ([]RayfileDownload, error) {
	lines := rayfileCmdRe.FindAllString(text, -1)
	if len(lines) == 0 {
		return nil, nil
	}
	var out []RayfileDownload
	seen := map[string]bool{}
	for _, line := range lines {
		rd, err := parseRayfileCommandLine(line)
		if err != nil {
			return nil, err
		}
		if !seen[rd.Canonical] {
			seen[rd.Canonical] = true
			out = append(out, rd)
		}
	}
	return out, nil
}

func tokenizeSimpleArgs(line string) ([]string, error) {
	var args []string
	var cur strings.Builder
	inSingle, inDouble := false, false
	flush := func() {
		if cur.Len() > 0 {
			args = append(args, cur.String())
			cur.Reset()
		}
	}
	for _, r := range line {
		switch {
		case inSingle:
			if r == '\'' {
				inSingle = false
			} else {
				cur.WriteRune(r)
			}
		case inDouble:
			if r == '"' {
				inDouble = false
			} else {
				cur.WriteRune(r)
			}
		case r == '\'':
			inSingle = true
		case r == '"':
			inDouble = true
		case r == ' ' || r == '\t':
			flush()
		default:
			cur.WriteRune(r)
		}
	}
	if inSingle || inDouble {
		return nil, errors.New("unterminated quote in rayfile-c command")
	}
	flush()
	return args, nil
}

func parseRayfileCommandLine(line string) (RayfileDownload, error) {
	args, err := tokenizeSimpleArgs(strings.TrimSpace(line))
	if err != nil {
		return RayfileDownload{}, err
	}
	if len(args) == 0 || args[0] != "rayfile-c" {
		return RayfileDownload{}, errors.New("not a rayfile-c command")
	}
	var rd RayfileDownload
	var op string
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "-a":
			if i+1 >= len(args) {
				return RayfileDownload{}, errors.New("missing rayfile -a host")
			}
			i++
			rd.Host = args[i]
		case "-P":
			if i+1 >= len(args) {
				return RayfileDownload{}, errors.New("missing rayfile -P port")
			}
			i++
			p, err := strconv.Atoi(args[i])
			if err != nil || p < 1 || p > 65535 {
				return RayfileDownload{}, fmt.Errorf("invalid rayfile port %q", args[i])
			}
			rd.Port = p
		case "-u":
			if i+1 >= len(args) {
				return RayfileDownload{}, errors.New("missing rayfile -u user")
			}
			i++
			rd.User = args[i]
		case "-w":
			if i+1 >= len(args) {
				return RayfileDownload{}, errors.New("missing rayfile -w password")
			}
			i++
			rd.Password = args[i]
		case "-o":
			if i+1 >= len(args) {
				return RayfileDownload{}, errors.New("missing rayfile -o op")
			}
			i++
			op = args[i]
		case "-s":
			if i+1 >= len(args) {
				return RayfileDownload{}, errors.New("missing rayfile -s remote path")
			}
			i++
			rd.RemotePath = args[i]
		case "-d", "-retry", "-retrytimeout", "-symbolic-links":
			// Known valued flags (ignored for security; local destination is always controlled by pipeline)
			if i+1 < len(args) {
				i++
			}
		case "-no-meta":
			// Known boolean flag
		default:
			// Ignore trailing non-flag prose after the command on the same line once -s is parsed.
			if rd.RemotePath != "" {
				i = len(args)
			}
		}
	}
	if op != "" && op != "download" {
		return RayfileDownload{}, fmt.Errorf("unsupported rayfile operation %q", op)
	}
	if !safeHostRe.MatchString(rd.Host) || rd.Port == 0 || !safeUserRe.MatchString(rd.User) || !safePassRe.MatchString(rd.Password) {
		return RayfileDownload{}, errors.New("invalid or incomplete rayfile connection parameters")
	}
	if err := validateRayRemotePath(rd.RemotePath); err != nil {
		return RayfileDownload{}, err
	}
	rd.RemotePath = strings.TrimRight(rd.RemotePath, "/")
	rd.Canonical = fmt.Sprintf("rayfile://%s:%d%s", strings.ToLower(rd.Host), rd.Port, rd.RemotePath)
	return rd, nil
}

func validateRayRemotePath(p string) error {
	if p == "" || !strings.HasPrefix(p, "/") {
		return errors.New("rayfile remote path must be absolute")
	}
	if strings.ContainsAny(p, "\r\n\x00\\`$;|&<>") {
		return errors.New("rayfile remote path contains forbidden characters")
	}
	for _, part := range strings.Split(p, "/") {
		if part == ".." || part == "." {
			return errors.New("rayfile remote path contains traversal segment")
		}
	}
	return nil
}

func normalizeRayfileAddress(address string) (string, error) {
	if !strings.HasPrefix(address, "rayfile://") {
		return "", errors.New("invalid rayfile URI scheme")
	}
	u, err := url.Parse(address)
	if err != nil {
		return "", err
	}
	host := strings.ToLower(u.Hostname())
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 || !safeHostRe.MatchString(host) || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("invalid rayfile URI authority")
	}
	if err := validateRayRemotePath(u.Path); err != nil {
		return "", err
	}
	cleanPath := strings.TrimRight(u.Path, "/")
	return fmt.Sprintf("rayfile://%s:%d%s", host, port, cleanPath), nil
}

// ParseMailMetadata extracts samples, estimated volume (GB), supplement flags, and transient credentials.
func ParseMailMetadata(m *Mail) MailMetadata {
	evidence, origDomain := activeMailEvidence(m)
	meta := MailMetadata{
		OrigSenderDomain: origDomain,
		Creds:            map[string]RuntimeCreds{},
	}
	if strings.Contains(m.Subject, "补测") || strings.Contains(m.Subject, "加测") {
		meta.IsSupplement = true
	}

	// 1. Collect sample codes from attachments first (most complete for Xingyuan QC.xls & Haplox .xlsx),
	//    then from active body text.
	seenSamples := map[string]bool{}
	addSample := func(info SampleCodeInfo) {
		if !seenSamples[info.RawID] {
			seenSamples[info.RawID] = true
			meta.Samples = append(meta.Samples, info)
		}
	}
	seenUnknown := map[string]bool{}
	addUnknown := func(tok string) {
		tok = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(tok), "等"))
		if tok == "" || seenSamples[tok] || seenUnknown[tok] {
			return
		}
		if _, ok := ParseSampleCode(tok); ok {
			return
		}
		if !candidateCodeRe.MatchString(tok) {
			return
		}
		seenUnknown[tok] = true
		meta.UnknownSamples = append(meta.UnknownSamples, tok)
	}
	var attGB float64
	for _, att := range m.Attachments {
		rows := parseTabularAttachment(att)
		gb, codes, unknowns := extractSamplesAndGBFromRows(rows)
		attGB += gb
		for _, c := range codes {
			addSample(c)
		}
		for _, u := range unknowns {
			addUnknown(u)
		}
	}
	// If tabular QC attachments already provided clean sample IDs, prefer them over
	// raw body text where HTML-to-plain tables may glue adjacent numeric columns together.
	if len(meta.Samples) == 0 && len(meta.UnknownSamples) == 0 {
		for _, c := range ExtractSampleCodes(evidence) {
			addSample(c)
		}
		if mNames := novogeneNamesRe.FindStringSubmatch(evidence); len(mNames) == 2 {
			for _, part := range strings.FieldsFunc(mNames[1], func(r rune) bool {
				return r == ',' || r == '，' || r == ';' || r == '；' || r == ' ' || r == '\t'
			}) {
				cleaned := strings.TrimSuffix(strings.TrimSpace(part), "等")
				if cleaned == "" {
					continue
				}
				if info, ok := ParseSampleCode(cleaned); ok {
					addSample(info)
				} else {
					addUnknown(cleaned)
				}
			}
		}
	}

	// 2. Extract declared delivery size (GB).
	if mSize := novogeneSizeRe.FindStringSubmatch(evidence); len(mSize) == 2 {
		if v, err := strconv.ParseFloat(mSize[1], 64); err == nil && v > 0 {
			meta.EstimatedGB = v
		}
	}
	if meta.EstimatedGB == 0 {
		if mSize := haploxSizeRe.FindStringSubmatch(evidence); len(mSize) == 3 {
			if v, err := strconv.ParseFloat(mSize[1], 64); err == nil && v > 0 {
				switch strings.ToUpper(mSize[2]) {
				case "T", "TB":
					meta.EstimatedGB = v * 1024
				case "M", "MB":
					meta.EstimatedGB = v / 1024
				default:
					meta.EstimatedGB = v
				}
			}
		}
	}
	if meta.EstimatedGB == 0 && attGB > 0 {
		// Xingyuan QC.xls reports Raw_Base(G); gzipped FASTQ is usually ~0.4-0.6x raw bases,
		// use full Raw_Base(G) as conservative upper bound for disk safety.
		meta.EstimatedGB = attGB
	}

	// 3. Declared sample count (Novogene explicitly gives "样品个数：8").
	if mc := novogeneCntRe.FindStringSubmatch(evidence); len(mc) == 2 {
		if n, err := strconv.Atoi(mc[1]); err == nil && n > 0 {
			meta.DeclaredCount = n
		}
	}
	if meta.DeclaredCount == 0 {
		meta.DeclaredCount = len(meta.Samples)
	}

	// 4. Transient OBS credentials (Xingyuan).
	akMatch := obsAKRe.FindStringSubmatch(evidence)
	skMatch := obsSKRe.FindStringSubmatch(evidence)
	epMatch := obsEPRe.FindStringSubmatch(evidence)
	obsEP := ""
	if len(epMatch) == 2 {
		obsEP = strings.ToLower(epMatch[1])
	}
	if len(akMatch) == 2 && len(skMatch) == 2 {
		for _, addr := range ExtractAddresses(evidence, []string{`(?i)obs://[^\s<>"'，。；（）]+`}) {
			if norm, err := normalizeAddress("xingyuan", addr); err == nil {
				meta.Creds[norm] = RuntimeCreds{
					OBSAccessKey: akMatch[1],
					OBSSecretKey: skMatch[1],
					OBSEndpoint:  obsEP,
				}
			}
		}
	}

	// 5. Transient Rayfile credentials (Haplox).
	if rays, err := ExtractRayfileDownloads(evidence); err == nil {
		for _, r := range rays {
			meta.Creds[r.Canonical] = RuntimeCreds{
				RayHost:      r.Host,
				RayPort:      r.Port,
				RayUser:      r.User,
				RayPassword:  r.Password,
				RayRemoteDir: r.RemotePath,
			}
		}
	}

	return meta
}

func parseTabularAttachment(att Attachment) [][]string {
	lower := strings.ToLower(att.Filename)
	switch {
	case strings.HasSuffix(lower, ".xlsx"):
		rows, err := parseXLSXRows(att.Data)
		if err == nil {
			return rows
		}
	case strings.HasSuffix(lower, ".xls"), strings.HasSuffix(lower, ".tsv"), strings.HasSuffix(lower, ".txt"), strings.HasSuffix(lower, ".csv"):
		// Xingyuan QC.xls is plain TSV text.
		if bytes.Contains(att.Data, []byte("\t")) {
			return parseDelimitedRows(string(att.Data), "\t")
		}
		if bytes.Contains(att.Data, []byte(",")) {
			return parseDelimitedRows(string(att.Data), ",")
		}
	}
	return nil
}

func parseDelimitedRows(text, sep string) [][]string {
	var rows [][]string
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		cols := strings.Split(line, sep)
		for i := range cols {
			cols[i] = strings.TrimSpace(cols[i])
		}
		rows = append(rows, cols)
	}
	return rows
}

func parseXLSXRows(data []byte) ([][]string, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	files := map[string]*zip.File{}
	var sheets []string
	for _, f := range zr.File {
		files[f.Name] = f
		if strings.HasPrefix(f.Name, "xl/worksheets/sheet") && strings.HasSuffix(f.Name, ".xml") {
			sheets = append(sheets, f.Name)
		}
	}
	sort.Strings(sheets)
	var sst []string
	if sf := files["xl/sharedStrings.xml"]; sf != nil {
		if rc, err := sf.Open(); err == nil {
			sst = decodeSharedStrings(rc)
			rc.Close()
		}
	}
	var allRows [][]string
	for _, sh := range sheets {
		rc, err := files[sh].Open()
		if err != nil {
			continue
		}
		rows := decodeSheetRows(rc, sst)
		rc.Close()
		allRows = append(allRows, rows...)
	}
	return allRows, nil
}

func decodeSharedStrings(r io.Reader) []string {
	type siText struct {
		T string `xml:"t"`
		R []struct {
			T string `xml:"t"`
		} `xml:"r"`
	}
	type sstDoc struct {
		SI []siText `xml:"si"`
	}
	var doc sstDoc
	if err := xml.NewDecoder(r).Decode(&doc); err != nil {
		return nil
	}
	out := make([]string, 0, len(doc.SI))
	for _, si := range doc.SI {
		if si.T != "" {
			out = append(out, si.T)
			continue
		}
		var b strings.Builder
		for _, run := range si.R {
			b.WriteString(run.T)
		}
		out = append(out, b.String())
	}
	return out
}

func decodeSheetRows(r io.Reader, sst []string) [][]string {
	type cell struct {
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
		var vals []string
		for _, c := range rw.Cells {
			val := ""
			switch c.Type {
			case "s":
				if idx, err := strconv.Atoi(strings.TrimSpace(c.V)); err == nil && idx >= 0 && idx < len(sst) {
					val = sst[idx]
				}
			case "inlineStr":
				val = c.IS.T
			default:
				val = c.V
			}
			vals = append(vals, strings.TrimSpace(val))
		}
		if len(vals) > 0 {
			out = append(out, vals)
		}
	}
	return out
}

func extractSamplesAndGBFromRows(rows [][]string) (float64, []SampleCodeInfo, []string) {
	if len(rows) == 0 {
		return 0, nil, nil
	}
	gbCol := -1
	sampleCol := -1
	externalSampleCol := -1
	for idx, h := range rows[0] {
		lh := strings.ToLower(strings.TrimSpace(h))
		if strings.Contains(lh, "raw_base(g)") || strings.Contains(lh, "raw_yield(g)") || strings.Contains(lh, "数据产量") {
			gbCol = idx
		}
		if lh == "外部样本编号" || lh == "送样样本编号" || lh == "客户样本编号" {
			externalSampleCol = idx
		} else if lh == "sample" || lh == "sample_id" || lh == "sampleid" || lh == "样品名称" || lh == "样本编号" || lh == "文库编号" {
			sampleCol = idx
		}
	}
	if externalSampleCol >= 0 {
		sampleCol = externalSampleCol
	}
	var totalGB float64
	var samples []SampleCodeInfo
	var unknowns []string
	seen := map[string]bool{}
	seenUnk := map[string]bool{}
	for rIdx, row := range rows {
		if rIdx > 0 && gbCol >= 0 && gbCol < len(row) {
			if v, err := strconv.ParseFloat(strings.TrimSpace(row[gbCol]), 64); err == nil && v > 0 {
				totalGB += v
			}
		}
		if rIdx > 0 && sampleCol >= 0 && sampleCol < len(row) {
			cell := strings.TrimSpace(row[sampleCol])
			if cell != "" {
				if info, ok := ParseSampleCode(cell); ok {
					if !seen[info.RawID] {
						seen[info.RawID] = true
						samples = append(samples, info)
					}
				} else if (candidateCodeRe.MatchString(cell) || isExplicitTableUnknownSample(cell)) && !seenUnk[cell] {
					seenUnk[cell] = true
					unknowns = append(unknowns, cell)
				}
			}
			continue
		}
		for _, cell := range row {
			if info, ok := ParseSampleCode(cell); ok && !seen[info.RawID] {
				seen[info.RawID] = true
				samples = append(samples, info)
			}
		}
	}
	return totalGB, samples, unknowns
}

func rayfileBasename(canonical string) string {
	u, err := url.Parse(canonical)
	if err != nil {
		return ""
	}
	return path.Base(strings.TrimRight(u.Path, "/"))
}

var explicitTableUnknownSampleRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._\-]{1,47}$`)

func isExplicitTableUnknownSample(cell string) bool {
	if !explicitTableUnknownSampleRe.MatchString(cell) {
		return false
	}
	hasLetter, hasDigit := false, false
	for _, r := range cell {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') {
			hasLetter = true
		} else if r >= '0' && r <= '9' {
			hasDigit = true
		}
	}
	return hasLetter && hasDigit
}
