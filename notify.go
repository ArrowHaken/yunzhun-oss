package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"log"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"net/url"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
)

// NotifyCfg configures automatic completion notification emails (e.g. Feishu Enterprise Mail SMTP).
type NotifyCfg struct {
	Enabled          bool     `yaml:"enabled"`
	SMTPHost         string   `yaml:"smtp_host"`
	SMTPPort         int      `yaml:"smtp_port"`
	SSL              bool     `yaml:"ssl"`
	From             string   `yaml:"from"`
	FromName         string   `yaml:"from_name,omitempty"`
	PasswordEnv      string   `yaml:"password_env"`
	Recipients       []string `yaml:"recipients"`
	AlertRecipients  []string `yaml:"alert_recipients,omitempty"`
	DiskHoldAlertHrs int      `yaml:"disk_hold_alert_hours,omitempty"`
	SubjectPrefix    string   `yaml:"subject_prefix,omitempty"`
	MonitorURL       string   `yaml:"monitor_url,omitempty"`
	AttachWebSummary bool     `yaml:"attach_web_summary"`
	MaxAttachMB      int      `yaml:"max_attach_mb,omitempty"`
	TimeoutSec       int      `yaml:"timeout,omitempty"`
}

func (n *NotifyCfg) UnmarshalYAML(decode func(any) error) error {
	type plain NotifyCfg
	v := plain{
		SMTPHost:         "smtp.feishu.cn",
		SMTPPort:         465,
		SSL:              true,
		FromName:         "云准生信交付自动化平台",
		PasswordEnv:      "FEISHU_MAIL_PASS",
		SubjectPrefix:    "【生信自动交付完成】",
		MonitorURL:       "https://artifact.catsco.cc/yunzhun-oss-monitor/",
		AttachWebSummary: true,
		MaxAttachMB:      25,
		DiskHoldAlertHrs: 72,
		TimeoutSec:       120,
	}
	if err := decode(&v); err != nil {
		return err
	}
	*n = NotifyCfg(v)
	return nil
}

func (n *NotifyCfg) Validate() error {
	if n == nil || !n.Enabled {
		return nil
	}
	if strings.TrimSpace(n.SMTPHost) == "" || n.SMTPPort < 1 || n.SMTPPort > 65535 {
		return errors.New("notify requires valid smtp_host and smtp_port")
	}
	if _, err := mail.ParseAddress(strings.TrimSpace(n.From)); err != nil {
		return fmt.Errorf("notify.from invalid email %q: %w", n.From, err)
	}
	if strings.TrimSpace(n.PasswordEnv) == "" {
		return errors.New("notify.password_env is required when notify.enabled is true")
	}
	if len(n.Recipients) == 0 {
		return errors.New("notify.recipients requires at least one recipient when notify.enabled is true")
	}
	for _, r := range n.Recipients {
		if _, err := mail.ParseAddress(strings.TrimSpace(r)); err != nil {
			return fmt.Errorf("notify.recipients invalid email %q: %w", r, err)
		}
	}
	for _, r := range n.AlertRecipients {
		if _, err := mail.ParseAddress(strings.TrimSpace(r)); err != nil {
			return fmt.Errorf("notify.alert_recipients invalid email %q: %w", r, err)
		}
	}
	if n.MaxAttachMB < 0 || n.MaxAttachMB > 100 {
		return errors.New("notify.max_attach_mb must be between 0 and 100")
	}
	if n.TimeoutSec <= 0 {
		n.TimeoutSec = 120
	}
	return nil
}

// MailAttachmentItem holds one attachment to embed in a notification email.
type MailAttachmentItem struct {
	Filename    string
	ContentType string
	Data        []byte
}

// NotificationBatch groups one completed delivery email (1..N tasks) and its completed sample groups.
type NotificationBatch struct {
	BatchKey string
	Tasks    []*Task
	Groups   []*SampleGroupRecord
}

// smtpSendFunc allows unit tests to intercept outgoing SMTP payloads without external network calls.
type smtpSendFunc func(ctx context.Context, cfg *NotifyCfg, password string, recipients []string, msg []byte) error

var defaultSMTPSender smtpSendFunc = sendSMTPMessage

// SendCompletionNotifications checks completed Phase A tasks whose Phase B sample groups have all
// reached analysisDone, sends one consolidated HTML+plain summary email per delivery batch, and
// stamps Task.NotifiedAt so notifications are strictly idempotent.
// When forceTarget is non-empty ("all" or a task ID prefix), already-notified matching batches are sent too.
func SendCompletionNotifications(ctx context.Context, remote Remote, cfg *Config, dlState *State, aState *AnalysisState, forceTarget string) (int, error) {
	if cfg == nil || cfg.Notify == nil || (!cfg.Notify.Enabled && strings.TrimSpace(forceTarget) == "") {
		return 0, nil
	}
	ncfg := cfg.Notify
	if dlState == nil || aState == nil {
		return 0, nil
	}
	password := strings.TrimSpace(os.Getenv(ncfg.PasswordEnv))
	if password == "" {
		return 0, fmt.Errorf("notify environment variable %s is empty", ncfg.PasswordEnv)
	}

	batches := collectNotifiableBatches(dlState, aState, strings.TrimSpace(forceTarget))
	if len(batches) == 0 {
		return 0, nil
	}

	sent := 0
	var errs []error
	for _, batch := range batches {
		var attachments []MailAttachmentItem
		attachNote := ""
		if ncfg.AttachWebSummary && ncfg.MaxAttachMB > 0 && remote != nil {
			maxBytes := int64(ncfg.MaxAttachMB) << 20
			attachments, attachNote = loadBatchWebSummaries(ctx, remote, batch.Groups, maxBytes)
		} else if !ncfg.AttachWebSummary {
			attachNote = "已配置不附带大型 HTML 附件，请点击下方监控台链接或前往集群归档目录直接查看官方 web_summary.html。"
		}

		subject, plainBody, htmlBody := RenderCompletionEmailContent(ncfg, batch, len(attachments) > 0, attachNote)
		rawMsg, err := BuildMultipartEmailMIME(ncfg.From, ncfg.FromName, ncfg.Recipients, subject, plainBody, htmlBody, attachments)
		if err != nil {
			errs = append(errs, err)
			continue
		}

		err = defaultSMTPSender(ctx, ncfg, password, ncfg.Recipients, rawMsg)
		if err != nil && len(attachments) > 0 && isLikelySMTPSizeError(err) {
			log.Printf("NOTIFY batch=%s attachment MIME rejected (%v); retrying without HTML attachments", batch.BatchKey, err)
			fallbackNote := fmt.Sprintf("本批次质控报告附件总大小超出邮件网关单封限额，系统已自动切换为纯汇总通知；请点击监控台在线报告链接或访问集群路径直接打开 web_summary.html。")
			subject2, plain2, html2 := RenderCompletionEmailContent(ncfg, batch, false, fallbackNote)
			if rawMsg2, bErr := BuildMultipartEmailMIME(ncfg.From, ncfg.FromName, ncfg.Recipients, subject2, plain2, html2, nil); bErr == nil {
				err = defaultSMTPSender(ctx, ncfg, password, ncfg.Recipients, rawMsg2)
			}
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("send notification for batch %s: %w", batch.BatchKey, err))
			continue
		}

		stamp := time.Now().UTC().Format(time.RFC3339)
		for _, t := range batch.Tasks {
			t.NotifiedAt = stamp
		}
		sent++
		log.Printf("NOTIFY sent completion email batch=%s samples=%d attachments=%d recipients=%s",
			batch.BatchKey, len(batch.Groups), len(attachments), strings.Join(ncfg.Recipients, ","))
	}
	return sent, errors.Join(errs...)
}

func isLikelySMTPSizeError(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "552") || strings.Contains(s, "size") || strings.Contains(s, "too large") || strings.Contains(s, "exceed")
}

func collectNotifiableBatches(dlState *State, aState *AnalysisState, forceTarget string) []NotificationBatch {
	byBatch := map[string][]*Task{}
	var order []string
	ids := make([]string, 0, len(dlState.Tasks))
	for id := range dlState.Tasks {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	for _, id := range ids {
		t := dlState.Tasks[id]
		if t == nil || t.Status != taskDone {
			continue
		}
		if forceTarget == "" && strings.TrimSpace(t.NotifiedAt) != "" {
			continue
		}
		if forceTarget != "" && forceTarget != "all" && !strings.HasPrefix(t.ID, forceTarget) && t.SourceUID != forceTarget {
			continue
		}
		key := strings.TrimSpace(t.SourceMailKey)
		if key == "" {
			key = "task:" + t.ID[:12]
		}
		if _, seen := byBatch[key]; !seen {
			order = append(order, key)
		}
		byBatch[key] = append(byBatch[key], t)
	}

	var out []NotificationBatch
	for _, key := range order {
		tasks := byBatch[key]
		allDone := true
		taskIDSet := map[string]bool{}
		sampleKeySet := map[string]bool{}
		for _, t := range tasks {
			if t.Status != taskDone {
				allDone = false
				break
			}
			taskIDSet[t.ID] = true
			for _, sc := range t.Samples {
				sampleKeySet[strings.ToUpper(sc.RawID)] = true
				sampleKeySet[strings.ToUpper(sc.SampleGroupKey())] = true
			}
		}
		if !allDone {
			continue
		}

		var groups []*SampleGroupRecord
		for _, g := range aState.Groups {
			if g == nil || g.ManualIgnored {
				continue
			}
			if groupMatchesBatch(g, taskIDSet, sampleKeySet) {
				groups = append(groups, g)
			}
		}
		if len(groups) == 0 {
			continue
		}
		sort.Slice(groups, func(i, j int) bool {
			return groups[i].DisplayID < groups[j].DisplayID
		})
		groupsAllDone := true
		for _, g := range groups {
			if g.Status != analysisDone {
				groupsAllDone = false
				break
			}
		}
		if !groupsAllDone {
			continue
		}
		out = append(out, NotificationBatch{
			BatchKey: key,
			Tasks:    tasks,
			Groups:   groups,
		})
	}
	return out
}

func groupMatchesBatch(g *SampleGroupRecord, taskIDSet, sampleKeySet map[string]bool) bool {
	for _, tid := range g.SourceTaskIDs {
		if taskIDSet[tid] {
			return true
		}
	}
	for _, lib := range g.Libraries {
		if lib == nil {
			continue
		}
		for _, tid := range lib.TaskIDs {
			if taskIDSet[tid] {
				return true
			}
		}
	}
	if sampleKeySet[strings.ToUpper(g.DisplayID)] || sampleKeySet[strings.ToUpper(g.GroupKey)] {
		return true
	}
	return false
}

func loadBatchWebSummaries(ctx context.Context, remote Remote, groups []*SampleGroupRecord, maxTotalBytes int64) ([]MailAttachmentItem, string) {
	var items []MailAttachmentItem
	var total int64
	perFileMax := maxTotalBytes
	if perFileMax > 16<<20 {
		perFileMax = 16 << 20
	}
	for _, g := range groups {
		// Support multiplexed 10x Flex deliveries containing multiple web_summary::<sub_id> reports.
		var subKeys []string
		for k, v := range g.Deliverables {
			if strings.HasPrefix(k, "web_summary::") && strings.TrimSpace(v) != "" {
				subKeys = append(subKeys, k)
			}
		}
		sort.Strings(subKeys)
		if len(subKeys) > 1 {
			for _, sk := range subKeys {
				subID := strings.TrimPrefix(sk, "web_summary::")
				wsPath := strings.TrimSpace(g.Deliverables[sk])
				data, err := readRemoteBytesForAttachment(ctx, remote, wsPath, perFileMax)
				if err != nil || len(data) == 0 {
					continue
				}
				if total+int64(len(data)) > maxTotalBytes {
					return nil, fmt.Sprintf("本批次含混样拆分子样本，web_summary.html 累计体积超过 %d MB 附件上限，为确保企微/飞书邮箱稳定投递已省略附件，请点击下方在线报告链接或前往集群路径查看。",
						maxTotalBytes>>20)
				}
				total += int64(len(data))
				items = append(items, MailAttachmentItem{
					Filename:    sanitizeRunID(g.DisplayID) + "_" + sanitizeRunID(subID) + "_web_summary.html",
					ContentType: "text/html; charset=utf-8",
					Data:        data,
				})
			}
			continue
		}

		var candidates []string
		if g.Deliverables != nil {
			if ws := strings.TrimSpace(g.Deliverables["web_summary"]); ws != "" {
				candidates = append(candidates, ws)
			}
		}
		if g.ArchiveDir != "" {
			candidates = append(candidates,
				path.Join(g.ArchiveDir, "outs", "web_summary.html"),
				path.Join(g.ArchiveDir, "outs", "per_sample_outs", sanitizeRunID(g.DisplayID), "web_summary.html"),
			)
		}
		var data []byte
		var err error
		for _, wsPath := range candidates {
			if wsPath == "" {
				continue
			}
			data, err = readRemoteBytesForAttachment(ctx, remote, wsPath, perFileMax)
			if err == nil && len(data) > 0 {
				break
			}
		}
		if len(data) == 0 {
			if err != nil {
				log.Printf("NOTIFY skip web_summary attachment for %s: %v", g.DisplayID, err)
			}
			continue
		}
		if total+int64(len(data)) > maxTotalBytes {
			return nil, fmt.Sprintf("本批次共 %d 个样本，web_summary.html 累计体积超过 %d MB 附件上限，为确保企微/飞书邮箱稳定投递已省略附件，请点击下方在线报告链接或前往集群路径查看。",
				len(groups), maxTotalBytes>>20)
		}
		total += int64(len(data))
		items = append(items, MailAttachmentItem{
			Filename:    sanitizeRunID(g.DisplayID) + "_web_summary.html",
			ContentType: "text/html; charset=utf-8",
			Data:        data,
		})
	}
	if len(items) > 0 {
		return items, fmt.Sprintf("已随信附带 %d 份官方质控报告（*_web_summary.html，总计 %.1f MB），下载后可直接用浏览器打开。",
			len(items), float64(total)/(1024*1024))
	}
	return nil, ""
}

func readRemoteBytesForAttachment(ctx context.Context, remote Remote, filename string, maxBytes int64) ([]byte, error) {
	if br, ok := remote.(BoundedByteReader); ok {
		return br.ReadFileBytes(ctx, filename, maxBytes)
	}
	s, err := remote.ReadFile(ctx, filename)
	if err != nil {
		return nil, err
	}
	if maxBytes > 0 && int64(len(s)) > maxBytes {
		return nil, fmt.Errorf("file %s exceeds %d bytes", filename, maxBytes)
	}
	return []byte(s), nil
}

func vendorDisplayName(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "xingyuan":
		return "星源生物 (华为云 OBS)"
	case "novogene":
		return "诺禾致源 (阿里云 OSS)"
	case "haplox":
		return "海普洛斯 (Rayfile)"
	case "jiema":
		return "解码生物 (阿里云 OSS)"
	case "skyseq":
		return "闪测商城 (火山云 TOS)"
	default:
		return v
	}
}

func speciesDisplayCN(sp string) string {
	switch NormalizeSpecies(sp) {
	case "Homo_sapiens":
		return "人 (GRCh38)"
	case "Mus_musculus":
		return "小鼠 (mm10)"
	case "Rattus_norvegicus":
		return "大鼠 (Rattus_norvegicus)"
	case "Danio_rerio":
		return "斑马鱼 (GRCz11.115)"
	default:
		if strings.TrimSpace(sp) == "" {
			return "—"
		}
		return sp
	}
}

func pickMetric(m map[string]string, keys ...string) string {
	if m == nil {
		return "—"
	}
	for _, k := range keys {
		if v := strings.TrimSpace(m[k]); v != "" {
			return v
		}
	}
	for _, k := range keys {
		for mk, mv := range m {
			if strings.EqualFold(strings.TrimSpace(mk), k) {
				if v := strings.TrimSpace(mv); v != "" {
					return v
				}
			}
		}
	}
	return "—"
}

// RenderCompletionEmailContent generates the email Subject, plain-text body, and styled HTML body.
func RenderCompletionEmailContent(ncfg *NotifyCfg, batch NotificationBatch, hasAttachments bool, attachNote string) (string, string, string) {
	cst := time.FixedZone("CST", 8*3600)
	nowCST := time.Now().In(cst).Format("2006-01-02 15:04:05 CST")

	var sampleIDs []string
	for _, g := range batch.Groups {
		sampleIDs = append(sampleIDs, g.DisplayID)
	}
	vendorLabel := ""
	var addrs []string
	origSubject := ""
	for _, t := range batch.Tasks {
		if vendorLabel == "" {
			vendorLabel = vendorDisplayName(t.Vendor)
		}
		addrs = append(addrs, t.Address)
		if origSubject == "" && strings.TrimSpace(t.SourceSubject) != "" {
			origSubject = strings.TrimSpace(t.SourceSubject)
		}
	}

	prefix := strings.TrimSpace(ncfg.SubjectPrefix)
	if prefix == "" {
		prefix = "【生信自动交付完成】"
	}
	sampleRange := strings.Join(sampleIDs, "、")
	if len(sampleIDs) > 4 {
		sampleRange = fmt.Sprintf("%s ~ %s 等 %d 例样本", sampleIDs[0], sampleIDs[len(sampleIDs)-1], len(sampleIDs))
	} else {
		sampleRange = fmt.Sprintf("%s（共 %d 例样本）", sampleRange, len(sampleIDs))
	}
	subject := fmt.Sprintf("%s %s - %s", prefix, vendorLabel, sampleRange)

	monitorURL := strings.TrimSpace(ncfg.MonitorURL)
	if monitorURL != "" && !strings.HasSuffix(monitorURL, "/") {
		monitorURL += "/"
	}

	// Plain text fallback
	var pt strings.Builder
	fmt.Fprintf(&pt, "云准医药 · 单细胞标准生信自动交付完成通知\n")
	fmt.Fprintf(&pt, "==================================================\n")
	if origSubject != "" {
		fmt.Fprintf(&pt, "原交付邮件：%s\n", origSubject)
	}
	fmt.Fprintf(&pt, "测序厂商：%s\n", vendorLabel)
	fmt.Fprintf(&pt, "数据源地址：%s\n", strings.Join(addrs, " ; "))
	fmt.Fprintf(&pt, "完成样本数：%d 例\n", len(batch.Groups))
	fmt.Fprintf(&pt, "完成时间：%s\n", nowCST)
	if monitorURL != "" {
		fmt.Fprintf(&pt, "全链路监控台：%s\n", monitorURL)
	}
	if attachNote != "" {
		fmt.Fprintf(&pt, "报告说明：%s\n", attachNote)
	}
	fmt.Fprintf(&pt, "\n样本质控与归档路径明细：\n")
	for _, g := range batch.Groups {
		sp := ""
		if g.Metadata != nil {
			sp = g.Metadata.Species
		}
		outsDir := path.Join(g.ArchiveDir, "outs")
		if g.Deliverables != nil && g.Deliverables["outs_dir"] != "" {
			outsDir = g.Deliverables["outs_dir"]
		}
		cells := pickMetric(g.Metrics, "Estimated Number of Cells", "Estimated number of cell", "Cells", "Annotated Cells")
		meanReads := pickMetric(g.Metrics, "Mean Reads per Cell", "Mean Raw Reads per Cell")
		medianGenes := pickMetric(g.Metrics, "Median Genes per Cell")
		genomeMap := pickMetric(g.Metrics, "Reads Mapped to Genome", "Mapped to genome", "Reads mapped to probe set")
		fmt.Fprintf(&pt, "- %s | 物种: %s | 流程: %s (%s) | 细胞数: %s | Mean Reads: %s | Median Genes: %s | 基因组比对: %s\n  集群路径: %s\n",
			g.DisplayID, speciesDisplayCN(sp), g.Pipeline, g.TargetNode, cells, meanReads, medianGenes, genomeMap, outsDir)
	}

	// Styled HTML body
	var hb strings.Builder
	hb.WriteString(`<!DOCTYPE html><html><head><meta charset="utf-8"></head><body style="margin:0;padding:20px;background:#f4f6fb;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI','PingFang SC','Microsoft YaHei',sans-serif;color:#1e293b;">`)
	hb.WriteString(`<div style="max-width:960px;margin:0 auto;background:#ffffff;border-radius:12px;border:1px solid #e2e8f0;overflow:hidden;">`)
	hb.WriteString(`<div style="background:linear-gradient(135deg,#1e40af,#2563eb);color:#ffffff;padding:20px 26px;">`)
	hb.WriteString(`<div style="font-size:18px;font-weight:700;">云准医药 · 单细胞标准生信自动交付报告</div>`)
	fmt.Fprintf(&hb, `<div style="font-size:13px;opacity:0.9;margin-top:4px;">已完成云端拉取 → MD5 校验 → 标准重命名 → 节点 NVMe SSD 计算 → 成果归档清理 · %s</div>`, html.EscapeString(nowCST))
	hb.WriteString(`</div><div style="padding:22px 26px;">`)

	hb.WriteString(`<table style="width:100%;border-collapse:collapse;font-size:13px;margin-bottom:18px;background:#f8fafc;border-radius:8px;">`)
	if origSubject != "" {
		fmt.Fprintf(&hb, `<tr><td style="padding:8px 12px;color:#64748b;width:110px;">原交付邮件</td><td style="padding:8px 12px;font-weight:600;color:#0f172a;">%s</td></tr>`, html.EscapeString(origSubject))
	}
	fmt.Fprintf(&hb, `<tr><td style="padding:8px 12px;color:#64748b;width:110px;">交付厂商</td><td style="padding:8px 12px;color:#0f172a;">%s</td></tr>`, html.EscapeString(vendorLabel))
	fmt.Fprintf(&hb, `<tr><td style="padding:8px 12px;color:#64748b;">云端源地址</td><td style="padding:8px 12px;font-family:Consolas,monospace;color:#334155;word-break:break-all;">%s</td></tr>`, html.EscapeString(strings.Join(addrs, " ; ")))
	fmt.Fprintf(&hb, `<tr><td style="padding:8px 12px;color:#64748b;">完成样本</td><td style="padding:8px 12px;color:#15803d;font-weight:700;">%d 例样本全部归档验收通过（临时 SSD 工作区已自动清理）</td></tr>`, len(batch.Groups))
	hb.WriteString(`</table>`)

	if attachNote != "" {
		bg := "#eff6ff"
		bd := "#bfdbfe"
		fg := "#1d4ed8"
		if !hasAttachments {
			bg = "#fffbeb"
			bd = "#fde68a"
			fg = "#b45309"
		}
		fmt.Fprintf(&hb, `<div style="padding:10px 14px;margin-bottom:18px;background:%s;border:1px solid %s;color:%s;border-radius:8px;font-size:13px;">%s</div>`,
			bg, bd, fg, html.EscapeString(attachNote))
	}

	hb.WriteString(`<div style="font-size:14px;font-weight:700;margin-bottom:10px;color:#0f172a;">样本质控指标与集群归档路径</div>`)
	hb.WriteString(`<table style="width:100%;border-collapse:collapse;font-size:12.5px;border:1px solid #e2e8f0;">`)
	hb.WriteString(`<thead><tr style="background:#f1f5f9;color:#475569;text-align:left;">`)
	for _, col := range []string{"样本编号", "物种 / 参考基因组", "流程 & 节点", "预估细胞数", "Mean Reads", "Median Genes", "Valid Barcodes", "基因组比对率", "集群交付目录 / 在线报告"} {
		fmt.Fprintf(&hb, `<th style="padding:9px 10px;border-bottom:1px solid #cbd5e1;">%s</th>`, html.EscapeString(col))
	}
	hb.WriteString(`</tr></thead><tbody>`)

	for idx, g := range batch.Groups {
		rowBg := "#ffffff"
		if idx%2 == 1 {
			rowBg = "#f8fafc"
		}
		sp := ""
		if g.Metadata != nil {
			sp = g.Metadata.Species
		}
		outsDir := path.Join(g.ArchiveDir, "outs")
		if g.Deliverables != nil && g.Deliverables["outs_dir"] != "" {
			outsDir = g.Deliverables["outs_dir"]
		}
		cells := pickMetric(g.Metrics, "Estimated Number of Cells", "Estimated number of cell", "Cells", "Annotated Cells")
		meanReads := pickMetric(g.Metrics, "Mean Reads per Cell", "Mean Raw Reads per Cell")
		medianGenes := pickMetric(g.Metrics, "Median Genes per Cell")
		validBC := pickMetric(g.Metrics, "Valid Barcodes", "cDNA Valid barcodes")
		genomeMap := pickMetric(g.Metrics, "Reads Mapped to Genome", "Mapped to genome", "Reads mapped to probe set")
		reportLink := ""
		if monitorURL != "" {
			var subIDs []string
			for k := range g.Deliverables {
				if strings.HasPrefix(k, "web_summary::") {
					subIDs = append(subIDs, strings.TrimPrefix(k, "web_summary::"))
				}
			}
			sort.Strings(subIDs)
			if len(subIDs) > 1 {
				var links []string
				for _, sid := range subIDs {
					links = append(links, fmt.Sprintf(`<a href="%sapi/web-summary?group=%s&sub=%s" style="color:#2563eb;text-decoration:none;font-weight:600;">%s</a>`,
						html.EscapeString(monitorURL), url.QueryEscape(g.GroupKey), url.QueryEscape(sid), html.EscapeString(sid)))
				}
				reportLink = fmt.Sprintf(`<div style="margin-top:4px;">子样本报告: %s</div>`, strings.Join(links, " · "))
			} else {
				reportLink = fmt.Sprintf(`<div style="margin-top:4px;"><a href="%sapi/web-summary?group=%s" style="color:#2563eb;text-decoration:none;font-weight:600;">在线打开 web_summary.html →</a></div>`,
					html.EscapeString(monitorURL), url.QueryEscape(g.GroupKey))
			}
		}
		fmt.Fprintf(&hb, `<tr style="background:%s;border-bottom:1px solid #e2e8f0;">`+
			`<td style="padding:9px 10px;font-weight:700;color:#0f172a;">%s</td>`+
			`<td style="padding:9px 10px;">%s</td>`+
			`<td style="padding:9px 10px;color:#475569;">%s<br><span style="color:#64748b;font-size:11.5px;">%s (Job %s)</span></td>`+
			`<td style="padding:9px 10px;font-weight:700;color:#15803d;">%s</td>`+
			`<td style="padding:9px 10px;">%s</td>`+
			`<td style="padding:9px 10px;">%s</td>`+
			`<td style="padding:9px 10px;">%s</td>`+
			`<td style="padding:9px 10px;font-weight:600;">%s</td>`+
			`<td style="padding:9px 10px;font-family:Consolas,monospace;font-size:11.5px;word-break:break-all;color:#334155;">%s%s</td>`+
			`</tr>`,
			rowBg,
			html.EscapeString(g.DisplayID),
			html.EscapeString(speciesDisplayCN(sp)),
			html.EscapeString(g.Pipeline),
			html.EscapeString(g.TargetNode),
			html.EscapeString(g.SGEJobID),
			html.EscapeString(cells),
			html.EscapeString(meanReads),
			html.EscapeString(medianGenes),
			html.EscapeString(validBC),
			html.EscapeString(genomeMap),
			html.EscapeString(outsDir),
			reportLink,
		)
	}
	hb.WriteString(`</tbody></table>`)

	if monitorURL != "" {
		fmt.Fprintf(&hb, `<div style="margin-top:20px;text-align:right;"><a href="%s" style="display:inline-block;background:#2563eb;color:#ffffff;text-decoration:none;padding:9px 18px;border-radius:8px;font-size:13px;font-weight:600;">打开云准生信全链路监控台</a></div>`,
			html.EscapeString(monitorURL))
	}
	hb.WriteString(`</div></div></body></html>`)
	return subject, pt.String(), hb.String()
}

// BuildMultipartEmailMIME builds an RFC 5322 / MIME message supporting UTF-8 text/plain + text/html and attachments.
func BuildMultipartEmailMIME(fromAddr, fromName string, recipients []string, subject, plainBody, htmlBody string, attachments []MailAttachmentItem) ([]byte, error) {
	var randBytes [12]byte
	if _, err := rand.Read(randBytes[:]); err != nil {
		return nil, err
	}
	tok := hex.EncodeToString(randBytes[:])
	altBoundary := "=_yz_alt_" + tok
	mixBoundary := "=_yz_mix_" + tok

	fromHeader := strings.TrimSpace(fromAddr)
	if strings.TrimSpace(fromName) != "" {
		fromHeader = fmt.Sprintf("%s <%s>", mime.QEncoding.Encode("utf-8", strings.TrimSpace(fromName)), strings.TrimSpace(fromAddr))
	}
	var cleanTo []string
	for _, r := range recipients {
		if t := strings.TrimSpace(r); t != "" {
			cleanTo = append(cleanTo, t)
		}
	}
	domain := "localhost"
	if at := strings.LastIndex(fromAddr, "@"); at >= 0 && at+1 < len(fromAddr) {
		domain = strings.TrimSpace(fromAddr[at+1:])
	}

	var buf bytes.Buffer
	fmt.Fprintf(&buf, "From: %s\r\n", fromHeader)
	fmt.Fprintf(&buf, "To: %s\r\n", strings.Join(cleanTo, ", "))
	fmt.Fprintf(&buf, "Subject: %s\r\n", mime.QEncoding.Encode("utf-8", subject))
	fmt.Fprintf(&buf, "Date: %s\r\n", time.Now().Format(time.RFC1123Z))
	fmt.Fprintf(&buf, "Message-ID: <%d.%s@%s>\r\n", time.Now().UnixNano(), tok[:12], domain)
	buf.WriteString("MIME-Version: 1.0\r\n")

	if len(attachments) > 0 {
		fmt.Fprintf(&buf, "Content-Type: multipart/mixed; boundary=%q\r\n\r\n", mixBoundary)
		fmt.Fprintf(&buf, "--%s\r\n", mixBoundary)
	}

	fmt.Fprintf(&buf, "Content-Type: multipart/alternative; boundary=%q\r\n\r\n", altBoundary)

	// Plain part
	fmt.Fprintf(&buf, "--%s\r\n", altBoundary)
	buf.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
	buf.WriteString("Content-Transfer-Encoding: base64\r\n\r\n")
	writeBase64Wrapped(&buf, []byte(plainBody))

	// HTML part
	fmt.Fprintf(&buf, "--%s\r\n", altBoundary)
	buf.WriteString("Content-Type: text/html; charset=utf-8\r\n")
	buf.WriteString("Content-Transfer-Encoding: base64\r\n\r\n")
	writeBase64Wrapped(&buf, []byte(htmlBody))
	fmt.Fprintf(&buf, "--%s--\r\n", altBoundary)

	if len(attachments) > 0 {
		for _, att := range attachments {
			ct := att.ContentType
			if ct == "" {
				ct = "application/octet-stream"
			}
			encodedName := mime.QEncoding.Encode("utf-8", att.Filename)
			fmt.Fprintf(&buf, "--%s\r\n", mixBoundary)
			fmt.Fprintf(&buf, "Content-Type: %s; name=%q\r\n", ct, encodedName)
			buf.WriteString("Content-Transfer-Encoding: base64\r\n")
			fmt.Fprintf(&buf, "Content-Disposition: attachment; filename=%q\r\n\r\n", encodedName)
			writeBase64Wrapped(&buf, att.Data)
		}
		fmt.Fprintf(&buf, "--%s--\r\n", mixBoundary)
	}
	return buf.Bytes(), nil
}

func writeBase64Wrapped(buf *bytes.Buffer, data []byte) {
	enc := base64.StdEncoding.EncodeToString(data)
	for i := 0; i < len(enc); i += 76 {
		end := i + 76
		if end > len(enc) {
			end = len(enc)
		}
		buf.WriteString(enc[i:end])
		buf.WriteString("\r\n")
	}
}

func extractPureEmail(addr string) string {
	if parsed, err := mail.ParseAddress(strings.TrimSpace(addr)); err == nil {
		return parsed.Address
	}
	return strings.TrimSpace(addr)
}

func sendSMTPMessage(ctx context.Context, ncfg *NotifyCfg, password string, recipients []string, msg []byte) error {
	timeout := time.Duration(ncfg.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	addr := net.JoinHostPort(ncfg.SMTPHost, strconv.Itoa(ncfg.SMTPPort))
	dialer := &net.Dialer{Timeout: timeout}
	rawConn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	_ = rawConn.SetDeadline(time.Now().Add(timeout))
	stop := context.AfterFunc(ctx, func() { _ = rawConn.Close() })
	defer stop()

	tlsCfg := &tls.Config{ServerName: ncfg.SMTPHost, MinVersion: tls.VersionTLS12}
	var client *smtp.Client
	if ncfg.SSL {
		tlsConn := tls.Client(rawConn, tlsCfg)
		if err := tlsConn.Handshake(); err != nil {
			_ = rawConn.Close()
			return err
		}
		client, err = smtp.NewClient(tlsConn, ncfg.SMTPHost)
		if err != nil {
			_ = tlsConn.Close()
			return err
		}
	} else {
		client, err = smtp.NewClient(rawConn, ncfg.SMTPHost)
		if err != nil {
			_ = rawConn.Close()
			return err
		}
		if err := client.StartTLS(tlsCfg); err != nil {
			_ = client.Close()
			return err
		}
	}
	defer client.Close()

	envelopeFrom := extractPureEmail(ncfg.From)
	auth := smtp.PlainAuth("", envelopeFrom, password, ncfg.SMTPHost)
	if err := client.Auth(auth); err != nil {
		return fmt.Errorf("SMTP auth failed: %w", err)
	}
	if err := client.Mail(envelopeFrom); err != nil {
		return fmt.Errorf("SMTP MAIL FROM failed: %w", err)
	}
	for _, r := range recipients {
		rcpt := extractPureEmail(r)
		if rcpt == "" {
			continue
		}
		if err := client.Rcpt(rcpt); err != nil {
			return fmt.Errorf("SMTP RCPT TO %s failed: %w", rcpt, err)
		}
	}
	wc, err := client.Data()
	if err != nil {
		return fmt.Errorf("SMTP DATA failed: %w", err)
	}
	if _, err := wc.Write(msg); err != nil {
		_ = wc.Close()
		return fmt.Errorf("SMTP write failed: %w", err)
	}
	if err := wc.Close(); err != nil {
		return fmt.Errorf("SMTP finalize failed: %w", err)
	}
	_ = client.Quit()
	return nil
}

// SendProlongedDiskHoldAlert sends a one-time fallback alert email when one or more Phase A
// deliveries have remained paused on disk-space guardrails beyond DiskHoldAlertHrs (default 72h),
// protecting against vendor download links expiring (15-30 days) unnoticed.
func SendProlongedDiskHoldAlert(ctx context.Context, cfg *Config, heldTasks []*Task, availByRoot map[string]int) error {
	if cfg == nil || cfg.Notify == nil || !cfg.Notify.Enabled || len(heldTasks) == 0 {
		return nil
	}
	ncfg := cfg.Notify
	password := os.Getenv(ncfg.PasswordEnv)
	if password == "" {
		return fmt.Errorf("notify password env %s is empty", ncfg.PasswordEnv)
	}
	recipients := ncfg.AlertRecipients
	if len(recipients) == 0 {
		recipients = ncfg.Recipients
	}
	if len(recipients) == 0 {
		return nil
	}
	alertHrs := ncfg.DiskHoldAlertHrs
	if alertHrs <= 0 {
		alertHrs = 72
	}
	subject := fmt.Sprintf("【生信磁盘空间不足超期提醒】%d 个测序批次已因集群空间不足暂停超过 %d 小时（请留意厂商链接有效期）", len(heldTasks), alertHrs)

	var pt strings.Builder
	var hb strings.Builder
	fmt.Fprintf(&pt, "集群磁盘安全护栏超期挂起提醒：\n以下 %d 个测序交付批次因集群 /share 剩余空间或配额不足，已持续暂停超过 %d 小时。\n系统正在每 2 分钟自动轮询集群剩余空间，清理空间达标后将自动解封续跑；请留意厂商云盘链接保留期（通常 15~30 天）。\n\n", len(heldTasks), alertHrs)

	hb.WriteString(`<!DOCTYPE html><html><head><meta charset="utf-8"></head><body style="margin:0;padding:20px;background:#f8fafc;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI','PingFang SC','Microsoft YaHei',sans-serif;color:#1e293b;">`)
	hb.WriteString(`<div style="max-width:780px;margin:0 auto;background:#ffffff;border-radius:12px;border:1px solid #fed7aa;overflow:hidden;">`)
	fmt.Fprintf(&hb, `<div style="background:#ea580c;color:#ffffff;padding:16px 22px;font-size:16px;font-weight:700;">⚠️ 集群磁盘空间不足超 %d 小时提醒（清理达标后自动续跑）</div>`, alertHrs)
	hb.WriteString(`<div style="padding:18px 22px;font-size:13.5px;line-height:1.6;">`)
	fmt.Fprintf(&hb, `<p style="margin-top:0;">以下 <b>%d</b> 个下机批次因集群 <code>/share</code> 剩余空间未达安全恢复线已挂起超过 <b>%d 小时</b>。系统每 2 分钟自动检测空间，一旦清理达标即自动恢复下载，无需人工点击；请避免拖延超过厂商云盘有效期（闪测 15 天 / 诺禾星源海普洛斯 15~30 天）：</p><ul style="padding-left:18px;">`, len(heldTasks), alertHrs)

	for _, t := range heldTasks {
		minAvail, _ := diskAutoResumeThresholdForTask(cfg.Runtime, t)
		root := ""
		if v := cfg.Vendors[t.Vendor]; v != nil {
			root = v.Server.DownloadRoot
			if root == "" {
				root = v.Server.Workdir
			}
		}
		avail := availByRoot[root]
		subj := t.SourceSubject
		if subj == "" {
			subj = t.Address
		}
		fmt.Fprintf(&pt, "- [%s] %s | 挂起时间: %s | 当前剩余: %d GB | 自动续跑需 >= %d GB\n  源地址: %s\n",
			t.Vendor, subj, t.DiskHeldSince, avail, minAvail, t.Address)
		fmt.Fprintf(&hb, `<li style="margin-bottom:8px;"><b>[%s] %s</b><br><span style="color:#64748b;">挂起起点：%s · 当前剩余：<b>%d GB</b> · 自动续跑线：<b>&gt;= %d GB</b></span><br><code style="font-size:12px;color:#475569;">%s</code></li>`,
			html.EscapeString(t.Vendor), html.EscapeString(subj), html.EscapeString(t.DiskHeldSince), avail, minAvail, html.EscapeString(t.Address))
	}
	hb.WriteString(`</ul>`)
	if strings.TrimSpace(ncfg.MonitorURL) != "" {
		fmt.Fprintf(&pt, "\n监控台地址：%s\n", ncfg.MonitorURL)
		fmt.Fprintf(&hb, `<div style="margin-top:16px;"><a href="%s" style="display:inline-block;background:#ea580c;color:#ffffff;text-decoration:none;padding:8px 16px;border-radius:6px;font-weight:600;">查看生信全链路监控台 →</a></div>`,
			html.EscapeString(ncfg.MonitorURL))
	}
	hb.WriteString(`</div></div></body></html>`)

	rawMsg, err := BuildMultipartEmailMIME(ncfg.From, ncfg.FromName, recipients, subject, pt.String(), hb.String(), nil)
	if err != nil {
		return err
	}
	sendCtx, cancel := context.WithTimeout(ctx, time.Duration(ncfg.TimeoutSec)*time.Second)
	defer cancel()
	return defaultSMTPSender(sendCtx, ncfg, password, recipients, rawMsg)
}
