package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAccountsShareTasksAndAcknowledgeIndependently(t *testing.T) {
	cfg := testConfig(t)
	cfg.Runtime.MaxAttempts = 1
	work, personal := cfg.Mailbox, cfg.Mailbox
	work.Host, personal.Host = "imap.exmail.qq.com", "imap.qq.com"
	workMail := &fakeMailbox{mails: []*Mail{delivery("1", "oss://bucket/a oss://bucket/b")}}
	qqMail := &fakeMailbox{mails: []*Mail{delivery("1", "oss://bucket/b/ oss://bucket/c")}}
	accounts := []mailAccount{{work, workMail}, {personal, qqMail}}
	remote := &fakeRemote{execute: func(source string, n int) (int, error) {
		if source == "oss://bucket/c" && n == 1 {
			return 67, nil
		}
		return 0, nil
	}}
	run := func(retry bool) error {
		return runAccounts(context.Background(), cfg, accounts, connector(remote), retry)
	}
	if err := run(false); err == nil || len(workMail.acked) != 1 || len(qqMail.acked) != 0 || remote.runs != 3 {
		t.Fatal(err, workMail.acked, qqMail.acked, remote.counts)
	}
	if err := run(true); err != nil || len(workMail.acked) != 1 || len(qqMail.acked) != 1 || remote.counts["oss://bucket/b"] != 1 || remote.runs != 4 {
		t.Fatal(err, workMail.acked, qqMail.acked, remote.counts)
	}
}

func TestMailboxRecoveryAddsOnlyNewAddresses(t *testing.T) {
	cfg := testConfig(t)
	qq := cfg.Mailbox
	qq.Host = "imap.qq.com"
	outage := errors.New("mailbox offline")
	workMail := &fakeMailbox{mails: []*Mail{delivery("1", "oss://bucket/b")}}
	qqMail := &fakeMailbox{fetchErr: outage}
	accounts := []mailAccount{{qq, qqMail}, {cfg.Mailbox, workMail}}
	remote := &fakeRemote{}
	run := func() error { return runAccounts(context.Background(), cfg, accounts, connector(remote), false) }
	if err := run(); !errors.Is(err, outage) || remote.runs != 1 || len(workMail.acked) != 1 {
		t.Fatal(err, remote.runs, workMail.acked)
	}
	qqMail.fetchErr = nil
	qqMail.mails = []*Mail{delivery("1", "oss://bucket/b oss://bucket/c")}
	if err := run(); err != nil || remote.runs != 2 || len(qqMail.acked) != 1 || len(workMail.acked) != 1 {
		t.Fatal(err, remote.runs, workMail.acked, qqMail.acked)
	}
}

func TestMailboxListConfiguration(t *testing.T) {
	example, err := os.ReadFile("config.yaml.example")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, found := strings.Cut(string(example), "\nssh:")
	if !found {
		t.Fatal("missing ssh configuration")
	}
	filename := filepath.Join(t.TempDir(), "config.yaml")
	load := func(accounts string) (*Config, error) {
		if err := os.WriteFile(filename, []byte(accounts+"\nssh:"+rest), 0600); err != nil {
			t.Fatal(err)
		}
		return loadConfig(filename)
	}
	item := "  - host: imap.qq.com\n    user: personal\n    password_env: QQ_MAIL_AUTH_CODE\n"
	cfg, err := load("mailboxes:\n" + item + "    since_days: 0\n")
	if err != nil {
		t.Fatal(err)
	}
	m := cfg.Mailboxes[0]
	if m.Port != 993 || !m.SSL || m.Folder != "INBOX" || m.SinceDays != 0 || m.SeenFilter != "ALL" {
		t.Fatal(m)
	}
	for _, data := range []string{"mailboxes: []", "mailboxes:\n" + item + item, "mailboxes:\n" + item + "    unexpected: true\n", "mailbox: {}\nmailboxes:\n" + item} {
		if _, err := load(data); err == nil {
			t.Fatalf("accepted configuration %q", data)
		}
	}
}
