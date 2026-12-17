package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runPipeline(ctx context.Context, cfg *Config, mb MailSource, connect func() (Remote, error), retryFailed bool) error {
	return runAccounts(ctx, cfg, []mailAccount{{cfg.Mailbox, mb}}, connect, retryFailed)
}

func testConfig(t *testing.T) *Config {
	t.Helper()
	root := t.TempDir()
	c := &Config{
		Mailbox: MailboxCfg{Host: "mail.example", Port: 993, SSL: true, User: "user@example.com", PasswordEnv: "MAIL_PASSWORD", Folder: "INBOX", SeenFilter: "ALL", MarkSeen: true, SinceDays: 14, TimeoutSec: 5, MaxMessages: 20, MaxMessageBytes: 1 << 20},
		SSH:     SSHCfg{Host: "server.example", Port: 22, User: "test", KnownHosts: filepath.Join(root, "known_hosts"), TimeoutSec: 5},
		Runtime: RuntimeCfg{StateFile: filepath.Join(root, "state.json"), MaxAttempts: 3, CommandTimeoutSec: 60},
		Vendors: map[string]*VendorCfg{
			"novogene": {Enabled: true, Server: VendorServerCfg{Workdir: "/scripts", TemplateConfig: "config-nova1.txt", RunScript: "run.sh", DownloadRoot: "/data", MD5File: "MD5.txt", OssDirKey: "oss-dir", VerifySubdir: "."}},
			"xingyuan": {Enabled: true, Server: VendorServerCfg{Workdir: "/obs", Obsutil: "obsutil", VerifySubdir: "."}},
		}}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	return c
}

type fakeMailbox struct {
	mails    []*Mail
	acked    []string
	ackErr   error
	fetchErr error
	valid    uint32
}

func (m *fakeMailbox) Fetch(skip func(string, uint32) bool) ([]*Mail, error) {
	var out []*Mail
	for _, v := range m.mails {
		if skip == nil || !skip(v.UID, v.UIDValidity) {
			out = append(out, v)
		}
	}
	return out, m.fetchErr
}
func (m *fakeMailbox) Validity() uint32 {
	if m.valid == 0 {
		return 1
	}
	return m.valid
}
func (m *fakeMailbox) MarkSeen(uid string) error {
	if m.ackErr != nil {
		return m.ackErr
	}
	m.acked = append(m.acked, uid)
	return nil
}
func (m *fakeMailbox) Close()         {}
func delivery(uid, body string) *Mail { return &Mail{UID: uid, UIDValidity: 1, BodyText: body} }

type fakeRemote struct {
	runs, writes int
	source       string
	counts       map[string]int
	execute      func(string, int) (int, error)
}

func (f *fakeRemote) Run(_ context.Context, cmd string, _ int) (*RunResult, error) {
	f.runs++
	if f.counts == nil {
		f.counts = map[string]int{}
	}
	f.counts[f.source]++
	rc := 0
	var err error
	if f.execute != nil {
		rc, err = f.execute(f.source, f.counts[f.source])
	}
	return &RunResult{RC: rc, Stdout: "test"}, err
}
func (f *fakeRemote) ReadFile(context.Context, string) (string, error) {
	return "oss-dir oss://bucket/original\nother=keep\n", nil
}
func (f *fakeRemote) WriteFile(_ context.Context, _ string, content string) error {
	f.writes++
	for _, line := range strings.Split(content, "\n") {
		if strings.HasPrefix(line, "oss-dir ") {
			f.source = strings.TrimPrefix(line, "oss-dir ")
		}
	}
	return nil
}
func (f *fakeRemote) Close()                    {}
func connector(r Remote) func() (Remote, error) { return func() (Remote, error) { return r, nil } }
func TestDryRunDoesNotConsumeTask(t *testing.T) {
	c := testConfig(t)
	c.Runtime.DryRun = true
	m := &fakeMailbox{mails: []*Mail{delivery("1", "oss://bucket/data")}}
	connect := func() (Remote, error) { t.Fatal("dry-run connected SSH"); return nil, nil }
	if err := runPipeline(context.Background(), c, m, connect, false); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{c.Runtime.StateFile, c.Runtime.StateFile + ".lock"} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("dry-run created %s", p)
		}
	}
	if len(m.acked) != 0 {
		t.Fatal("dry-run acknowledged mail")
	}
	c.Runtime.DryRun = false
	r := &fakeRemote{}
	if err := runPipeline(context.Background(), c, m, connector(r), false); err != nil {
		t.Fatal(err)
	}
	if r.runs != 1 || len(m.acked) != 1 {
		t.Fatal(r.runs, m.acked)
	}
}
func TestEveryAddressDownloadsAndRetriesSameSource(t *testing.T) {
	c := testConfig(t)
	m := &fakeMailbox{mails: []*Mail{delivery("1", "oss://bucket/data-a oss://bucket/data-b")}}
	r := &fakeRemote{execute: func(_ string, n int) (int, error) {
		if n == 1 {
			return 67, nil
		}
		return 0, nil
	}}
	if err := runPipeline(context.Background(), c, m, connector(r), false); err != nil {
		t.Fatal(err)
	}
	if r.runs != 4 || r.writes != 4 || len(m.acked) != 1 {
		t.Fatal(r.runs, r.writes, m.acked)
	}
	s, err := LoadState(c.Runtime.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Tasks) != 2 {
		t.Fatal(s)
	}
	for _, task := range s.Tasks {
		if task.Status != taskDone || task.Attempts != 2 || task.OutputDir == "" {
			t.Fatal(task)
		}
	}
}
func TestFailedTaskNotAcknowledgedAndCanResume(t *testing.T) {
	c := testConfig(t)
	c.Runtime.MaxAttempts = 1
	m := &fakeMailbox{mails: []*Mail{delivery("1", "oss://bucket/data-a oss://bucket/data-b")}}
	broken := true
	r := &fakeRemote{execute: func(address string, _ int) (int, error) {
		if broken && strings.HasSuffix(address, "data-b") {
			return 67, nil
		}
		return 0, nil
	}}
	if err := runPipeline(context.Background(), c, m, connector(r), false); err == nil {
		t.Fatal("expected failure")
	}
	if len(m.acked) != 0 || r.counts["oss://bucket/data-a"] != 1 {
		t.Fatal(m.acked, r.counts)
	}
	broken = false
	if err := runPipeline(context.Background(), c, m, connector(r), true); err != nil {
		t.Fatal(err)
	}
	if len(m.acked) != 1 || r.counts["oss://bucket/data-a"] != 1 || r.counts["oss://bucket/data-b"] != 2 {
		t.Fatal(m.acked, r.counts)
	}
}
func TestAckFailureDoesNotRepeatDownload(t *testing.T) {
	c := testConfig(t)
	m := &fakeMailbox{mails: []*Mail{delivery("1", "oss://bucket/data")}, ackErr: errors.New("disconnected")}
	r := &fakeRemote{}
	if err := runPipeline(context.Background(), c, m, connector(r), false); err == nil {
		t.Fatal("expected ack failure")
	}
	m.ackErr = nil
	if err := runPipeline(context.Background(), c, m, func() (Remote, error) { t.Fatal("completed task reconnected"); return nil, nil }, false); err != nil {
		t.Fatal(err)
	}
	if r.runs != 1 || len(m.acked) != 1 {
		t.Fatal(r.runs, m.acked)
	}
}
func TestDuplicateDeliveryIsIdempotent(t *testing.T) {
	c := testConfig(t)
	m := &fakeMailbox{mails: []*Mail{delivery("1", "oss://bucket/data"), delivery("2", "oss://bucket/data/")}}
	r := &fakeRemote{}
	if err := runPipeline(context.Background(), c, m, connector(r), false); err != nil {
		t.Fatal(err)
	}
	if r.runs != 1 || len(m.acked) != 2 {
		t.Fatal(r.runs, m.acked)
	}
	if err := runPipeline(context.Background(), c, m, func() (Remote, error) { t.Fatal("connected again"); return nil, nil }, false); err != nil {
		t.Fatal(err)
	}
}
func TestRemoteLockBusyDoesNotBurnAttempts(t *testing.T) {
	c := testConfig(t)
	m := &fakeMailbox{mails: []*Mail{delivery("1", "oss://bucket/data")}}
	r := &fakeRemote{execute: func(string, int) (int, error) { return 75, nil }}
	if err := runPipeline(context.Background(), c, m, connector(r), false); err == nil {
		t.Fatal("expected busy")
	}
	s, _ := LoadState(c.Runtime.StateFile)
	for _, task := range s.Tasks {
		if task.Attempts != 0 || task.Status != taskPending {
			t.Fatal(task)
		}
	}
	if len(m.acked) != 0 {
		t.Fatal(m.acked)
	}
}
func TestUnknownRemoteCompletionStopsFurtherDownloads(t *testing.T) {
	c := testConfig(t)
	m := &fakeMailbox{mails: []*Mail{delivery("1", "oss://bucket/data-a oss://bucket/data-b")}}
	r := &fakeRemote{execute: func(string, int) (int, error) { return 0, ErrRemoteUncertain }}
	if err := runPipeline(context.Background(), c, m, connector(r), false); !errors.Is(err, ErrRemoteUncertain) {
		t.Fatal(err)
	}
	if r.runs != 1 || len(m.acked) != 0 {
		t.Fatal(r.runs, m.acked)
	}
	// Discovery is durable, so pending work resumes even when the next mail scan is empty.
	m.mails = nil
	r.execute = nil
	if err := runPipeline(context.Background(), c, m, connector(r), false); err != nil {
		t.Fatal(err)
	}
	if r.runs != 3 || len(m.acked) != 1 {
		t.Fatal(r.runs, m.acked)
	}
}
func TestExtractionFailureBlocksMailUntilRetry(t *testing.T) {
	c := testConfig(t)
	bad := delivery("1", "oss://Bad_Bucket/data")
	m := &fakeMailbox{mails: []*Mail{bad}}
	noSSH := func() (Remote, error) { t.Fatal("blocked mail connected SSH"); return nil, nil }
	if err := runPipeline(context.Background(), c, m, noSSH, false); err == nil || !strings.Contains(err.Error(), "mail blocked") {
		t.Fatal(err)
	}
	s, _ := LoadState(c.Runtime.StateFile)
	if len(s.Messages) != 1 || len(s.Tasks) != 0 || len(m.acked) != 0 {
		t.Fatal(s, m.acked)
	}
	for _, rec := range s.Messages {
		if rec.Error == "" || rec.Ignored {
			t.Fatal("failure cached as irrelevant", rec)
		}
	}
	// Blocked mail is skipped (not re-extracted) but keeps the run failing.
	bad.BodyText = "oss://bucket/data"
	if err := runPipeline(context.Background(), c, m, noSSH, false); err == nil {
		t.Fatal("blocked mail stopped reporting")
	}
	// -retry-failed forgets the block, so the fixed mail is extracted and delivered.
	r := &fakeRemote{}
	if err := runPipeline(context.Background(), c, m, connector(r), true); err != nil {
		t.Fatal(err)
	}
	if r.runs != 1 || len(m.acked) != 1 {
		t.Fatal(r.runs, m.acked)
	}
}
func TestUIDValiditySeparatesMessages(t *testing.T) {
	if mailboxScope(MailboxCfg{Host: "a", User: "u", Folder: "INBOX"}, 1) == mailboxScope(MailboxCfg{Host: "a", User: "u", Folder: "INBOX"}, 2) {
		t.Fatal("UIDVALIDITY collision")
	}
}
