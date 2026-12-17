package main

import (
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	_ "github.com/emersion/go-message/charset"
	"github.com/emersion/go-message/mail"
	"golang.org/x/net/html"
)

type Mail struct {
	UID, MsgID, Subject, Sender, SenderAddr, SenderDomain, Date, BodyText, BodyHTML string
	UIDValidity                                                                     uint32
	Attachments                                                                     []Attachment
}
type Mailbox struct {
	cfg         MailboxCfg
	password    string
	client      *imapclient.Client
	conn        net.Conn
	UIDValidity uint32
}

func NewMailbox(cfg MailboxCfg, password string) *Mailbox {
	return &Mailbox{cfg: cfg, password: password}
}
func (m *Mailbox) deadline() {
	if m.conn != nil {
		_ = m.conn.SetDeadline(time.Now().Add(time.Duration(m.cfg.TimeoutSec) * time.Second))
	}
}
func (m *Mailbox) connect() error {
	if m.client != nil {
		return nil
	}
	if m.password == "" {
		return fmt.Errorf("environment variable %s is empty", m.cfg.PasswordEnv)
	}
	dialer := &net.Dialer{Timeout: time.Duration(m.cfg.TimeoutSec) * time.Second}
	address := net.JoinHostPort(m.cfg.Host, strconv.Itoa(m.cfg.Port))
	raw, err := dialer.Dial("tcp", address)
	if err != nil {
		return err
	}
	m.conn = raw
	m.deadline()
	opts := &imapclient.Options{TLSConfig: &tls.Config{ServerName: m.cfg.Host, MinVersion: tls.VersionTLS12}}
	if m.cfg.SSL {
		secure := tls.Client(raw, opts.TLSConfig)
		if err = secure.Handshake(); err != nil {
			raw.Close()
			return err
		}
		m.client = imapclient.New(secure, opts)
		if err = m.client.WaitGreeting(); err != nil {
			m.Close()
			return err
		}
	} else {
		m.client, err = imapclient.NewStartTLS(raw, opts)
		if err != nil {
			raw.Close()
			return err
		}
	}
	if err = m.client.Login(m.cfg.User, m.password).Wait(); err != nil {
		m.Close()
		return err
	}
	return nil
}
func (m *Mailbox) Close() {
	if m.client != nil {
		_ = m.client.Close()
	}
	if m.conn != nil {
		_ = m.conn.Close()
	}
}
func htmlEvidence(body string) string {
	z := html.NewTokenizer(strings.NewReader(body))
	var b strings.Builder
	skip := 0
	for {
		switch z.Next() {
		case html.ErrorToken:
			return b.String()
		case html.StartTagToken, html.SelfClosingTagToken:
			tok := z.Token()
			if tok.Data == "script" || tok.Data == "style" {
				skip++
				continue
			}
			if skip > 0 {
				continue
			}
			b.WriteByte('\n')
			for _, a := range tok.Attr {
				if a.Key == "href" {
					b.WriteString(a.Val)
					b.WriteByte('\n')
				}
			}
		case html.EndTagToken:
			tok := z.Token()
			if (tok.Data == "script" || tok.Data == "style") && skip > 0 {
				skip--
			}
			if skip == 0 {
				b.WriteByte('\n')
			}
		case html.TextToken:
			if skip == 0 {
				b.Write(z.Text())
				b.WriteByte(' ')
			}
		}
	}
}
func parseBody(r *mail.Reader, limit int64) (string, string, []Attachment, error) {
	var plain, rich strings.Builder
	var attachments []Attachment
	var total int64
	for {
		part, err := r.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", "", nil, err
		}
		switch h := part.Header.(type) {
		case *mail.InlineHeader:
			ct, _, err := h.ContentType()
			if err != nil {
				return "", "", nil, err
			}
			if ct != "text/plain" && ct != "text/html" {
				continue
			}
			b, err := io.ReadAll(io.LimitReader(part.Body, limit-total+1))
			if err != nil {
				return "", "", nil, err
			}
			total += int64(len(b))
			if total > limit {
				return "", "", nil, errors.New("decoded message exceeds size limit")
			}
			if ct == "text/plain" {
				plain.Write(b)
				plain.WriteByte('\n')
			} else {
				rich.Write(b)
				rich.WriteByte('\n')
			}
		case *mail.AttachmentHeader:
			fname, _ := h.Filename()
			ct, _, _ := h.ContentType()
			lower := strings.ToLower(fname)
			// Only buffer small tabular QC attachments (.xls/.xlsx/.tsv/.csv/.txt) within size limit.
			if strings.HasSuffix(lower, ".xlsx") || strings.HasSuffix(lower, ".xls") ||
				strings.HasSuffix(lower, ".tsv") || strings.HasSuffix(lower, ".csv") || strings.HasSuffix(lower, ".txt") {
				b, err := io.ReadAll(io.LimitReader(part.Body, limit-total+1))
				if err != nil {
					return "", "", nil, err
				}
				total += int64(len(b))
				if total > limit {
					return "", "", nil, errors.New("decoded message exceeds size limit")
				}
				attachments = append(attachments, Attachment{Filename: fname, ContentType: ct, Data: b})
			}
		}
	}
	text := strings.TrimSpace(plain.String())
	h := strings.TrimSpace(rich.String())
	if h != "" {
		text += "\n" + htmlEvidence(h)
	}
	return strings.TrimSpace(text), h, attachments, nil
}
func parseMail(raw []byte, uid imap.UID, validity uint32, limit int64) (*Mail, error) {
	r, err := mail.CreateReader(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	text, h, attachments, err := parseBody(r, limit)
	if err != nil {
		return nil, err
	}
	subject, err := r.Header.Subject()
	if err != nil {
		return nil, err
	}
	id, _ := r.Header.MessageID()
	date, _ := r.Header.Date()
	from, _ := r.Header.AddressList("From")
	m := &Mail{UID: fmt.Sprint(uid), UIDValidity: validity, MsgID: id, Subject: subject, Date: date.Format(time.RFC3339), BodyText: text, BodyHTML: h, Attachments: attachments}
	if len(from) > 0 {
		m.Sender = from[0].String()
		m.SenderAddr = strings.ToLower(from[0].Address)
		if i := strings.LastIndex(m.SenderAddr, "@"); i >= 0 {
			m.SenderDomain = m.SenderAddr[i+1:]
		}
	}
	return m, nil
}
func (m *Mailbox) Fetch(skip func(string, uint32) bool) ([]*Mail, error) {
	if err := m.connect(); err != nil {
		return nil, err
	}
	m.deadline()
	selected, err := m.client.Select(m.cfg.Folder, &imap.SelectOptions{ReadOnly: !m.cfg.MarkSeen}).Wait()
	if err != nil {
		return nil, err
	}
	m.UIDValidity = selected.UIDValidity
	crit := &imap.SearchCriteria{}
	if m.cfg.SeenFilter == "UNSEEN" {
		crit.NotFlag = []imap.Flag{imap.FlagSeen}
	}
	if m.cfg.SinceDays > 0 {
		crit.Since = time.Now().AddDate(0, 0, -m.cfg.SinceDays)
	}
	data, err := m.client.UIDSearch(crit, nil).Wait()
	if err != nil {
		return nil, err
	}
	uids := data.AllUIDs()
	sort.Slice(uids, func(i, j int) bool { return uids[i] < uids[j] })
	var out []*Mail
	var errs []error
	count := 0
	for _, uid := range uids {
		if skip != nil && skip(fmt.Sprint(uid), m.UIDValidity) {
			continue
		}
		if count >= m.cfg.MaxMessages {
			break
		}
		count++
		m.deadline()
		messages, err := m.client.Fetch(imap.UIDSetNum(uid), &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{{Peek: true, Partial: &imap.SectionPartial{Size: m.cfg.MaxMessageBytes + 1}}}}).Collect()
		if err != nil {
			return out, errors.Join(append(errs, err)...)
		}
		for _, msg := range messages {
			for _, part := range msg.BodySection {
				if int64(len(part.Bytes)) > m.cfg.MaxMessageBytes {
					errs = append(errs, fmt.Errorf("mail UID %d too large", uid))
					continue
				}
				parsed, err := parseMail(part.Bytes, uid, m.UIDValidity, m.cfg.MaxMessageBytes)
				if err != nil {
					errs = append(errs, fmt.Errorf("mail UID %d: %w", uid, err))
					continue
				}
				out = append(out, parsed)
			}
		}
	}
	return out, errors.Join(errs...)
}
func (m *Mailbox) Validity() uint32 { return m.UIDValidity }
func (m *Mailbox) MarkSeen(uidStr string) error {
	uid, err := strconv.ParseUint(uidStr, 10, 32)
	if err != nil || uid == 0 {
		return errors.New("invalid message UID")
	}
	m.deadline()
	return m.client.Store(imap.UIDSetNum(imap.UID(uid)), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagSeen}}, nil).Close()
}
func mailboxScope(cfg MailboxCfg, validity uint32) string {
	return digest(cfg.Host, fmt.Sprint(cfg.Port), cfg.User, cfg.Folder, fmt.Sprint(validity))
}
func messageKey(scope, uid string) string { return digest(scope, uid) }
