package main

import (
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

type mailLiteral struct {
	*strings.Reader
	length int64
}

func (m mailLiteral) Size() int64 { return m.length }
func testMailbox(t *testing.T, cfg MailboxCfg, bodies ...string) *Mailbox {
	t.Helper()
	backend := imapmemserver.New()
	u := imapmemserver.NewUser("test", "password")
	if err := u.Create("INBOX", nil); err != nil {
		t.Fatal(err)
	}
	for _, body := range bodies {
		raw := "From: sender@example.com\r\nSubject: Delivery\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + body
		if _, err := u.Append("INBOX", mailLiteral{strings.NewReader(raw), int64(len(raw))}, &imap.AppendOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	backend.AddUser(u)
	server := imapserver.New(&imapserver.Options{InsecureAuth: true, NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
		return backend.NewSession(), nil, nil
	}})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	client, err := imapclient.DialInsecure(listener.Addr().String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Login("test", "password").Wait(); err != nil {
		t.Fatal(err)
	}
	m := &Mailbox{cfg: cfg, client: client}
	t.Cleanup(m.Close)
	return m
}
func TestIMAPPeekDoesNotConsumeMail(t *testing.T) {
	cfg := testConfig(t).Mailbox
	cfg.SeenFilter = "UNSEEN"
	cfg.MarkSeen = true
	m := testMailbox(t, cfg, "oss://bucket/data")
	for i := 0; i < 2; i++ {
		messages, err := m.Fetch(nil)
		if err != nil || len(messages) != 1 {
			t.Fatal(messages, err)
		}
		if messages[0].UIDValidity == 0 {
			t.Fatal("missing UIDVALIDITY")
		}
	}
	if err := m.MarkSeen("1"); err != nil {
		t.Fatal(err)
	}
	messages, err := m.Fetch(nil)
	if err != nil || len(messages) != 0 {
		t.Fatal(messages, err)
	}
	m.cfg.SeenFilter = "ALL"
	messages, err = m.Fetch(nil)
	if err != nil || len(messages) != 1 {
		t.Fatal(messages, err)
	}
}
func TestIMAPLimitSkipsAlreadyProcessedUIDs(t *testing.T) {
	cfg := testConfig(t).Mailbox
	cfg.MaxMessages = 1
	m := testMailbox(t, cfg, "first", "second")
	messages, err := m.Fetch(func(uid string, _ uint32) bool { return uid == "1" })
	if err != nil || len(messages) != 1 || messages[0].UID != "2" {
		t.Fatal(messages, err)
	}
}
func TestIMAPRejectsOversizedMailWithoutMarkingSeen(t *testing.T) {
	cfg := testConfig(t).Mailbox
	cfg.SeenFilter = "UNSEEN"
	cfg.MaxMessageBytes = 16
	m := testMailbox(t, cfg, "oss://bucket/data")
	if _, err := m.Fetch(nil); err == nil {
		t.Fatal("accepted oversized message")
	}
	m.cfg.MaxMessageBytes = 1 << 20
	messages, err := m.Fetch(nil)
	if err != nil || len(messages) != 1 {
		t.Fatal(messages, err)
	}
}
func TestChineseCharsetAndHTMLLinks(t *testing.T) {
	gb := "From: sender@example.com\r\nSubject: =?gb18030?B?1tDOxA==?=\r\nContent-Type: text/plain; charset=gb18030\r\n\r\n" + string([]byte{0xd6, 0xd0, 0xce, 0xc4}) + " oss://bucket/data"
	parsed, err := parseMail([]byte(gb), 1, 1, 1<<20)
	if err != nil || !strings.Contains(parsed.BodyText, "中文") || parsed.Subject != "中文" {
		t.Fatal(parsed, err)
	}
	raw := "From: sender@example.com\r\nSubject: Delivery\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<a href=\"oss://bucket/data&#45;1\">下载数据</a><script>obs://evil/ignored</script>"
	parsed, err = parseMail([]byte(raw), 1, 1, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(parsed.BodyText, "oss://bucket/data-1") || strings.Contains(mailEvidence(parsed), "evil") {
		t.Fatal(fmt.Sprintf("%+v", parsed))
	}
}
