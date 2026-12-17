package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStateAtomicSaveAndCorruption(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "nested", "tasks.json")
	s, err := LoadState(filename)
	if err != nil {
		t.Fatal(err)
	}
	id := digest("test")
	s.Tasks[id] = &Task{ID: id, Status: taskPending}
	if err = s.Save(filename); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadState(filename)
	if err != nil || loaded.Tasks[id].Status != taskPending {
		t.Fatal(loaded, err)
	}
	info, _ := os.Stat(filename)
	if info.Mode().Perm() != 0600 {
		t.Fatal(info.Mode())
	}
	files, _ := filepath.Glob(filepath.Join(filepath.Dir(filename), ".tasks-*.tmp"))
	if len(files) != 0 {
		t.Fatal(files)
	}
	if err = os.WriteFile(filename, []byte(`{"version":2,"tasks":`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = LoadState(filename); err == nil {
		t.Fatal("corrupt state silently reset")
	}
	if err = os.WriteFile(filename, []byte(`{"processed":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = LoadState(filename); err == nil {
		t.Fatal("legacy state silently trusted")
	}
}
func TestStateLockExcludesConcurrentRuns(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "state.lock")
	unlock, err := acquireLock(filename)
	if err != nil {
		t.Fatal(err)
	}
	if other, err := acquireLock(filename); err == nil {
		other()
		t.Fatal("acquired duplicate lock")
	}
	unlock()
	unlock2, err := acquireLock(filename)
	if err != nil {
		t.Fatal(err)
	}
	unlock2()
}
func TestConfigDefaultsAndStrictValidation(t *testing.T) {
	base := `mailbox:
  host: mail.example
  user: user@example.com
  password_env: MAIL_PASSWORD
ssh:
  host: server.example
  user: download
vendors:
  novogene:
    enabled: true
    server:
      workdir: /scripts
      template_config: config.txt
      run_script: run.sh
      download_root: /data
`
	filename := filepath.Join(t.TempDir(), "config.yaml")
	os.WriteFile(filename, []byte(base), 0600)
	cfg, err := loadConfig(filename)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Runtime.DryRun || cfg.Mailbox.SeenFilter != "ALL" || !filepath.IsAbs(cfg.Runtime.StateFile) || cfg.Vendors["novogene"].Server.MD5File != "MD5.txt" {
		t.Fatal(cfg)
	}
	for name, suffix := range map[string]string{"unknown": "mystery: true\n", "extra YAML": "---\na: b\n", "zero attempts": "runtime:\n  max_attempts: 0\n", "removed llm": "llm:\n  enabled: false\n"} {
		t.Run(name, func(t *testing.T) {
			os.WriteFile(filename, []byte(base+suffix), 0600)
			if _, err := loadConfig(filename); err == nil {
				t.Fatal("invalid config accepted")
			}
		})
	}
	cfg.Vendors["novogene"].AddressPatterns = []string{"["}
	if err = cfg.Validate(); err == nil {
		t.Fatal("invalid regex accepted")
	}
}
func TestClassifyAllIsDeterministicAndComplete(t *testing.T) {
	vendors := testConfig(t).Vendors
	m := delivery("1", "oss://bucket/data obs://bucket/other oss://bucket/data/")
	for i := 0; i < 100; i++ {
		groups, err := ClassifyAll(m, vendors)
		if err != nil || len(groups) != 2 || groups[0].Vendor != "novogene" || len(groups[0].Addresses) != 1 || groups[1].Vendor != "xingyuan" {
			t.Fatal(groups, err)
		}
	}
	vendors["xingyuan"].Enabled = false
	if _, err := ClassifyAll(m, vendors); err == nil {
		t.Fatal("silently omitted disabled delivery")
	}
}
func TestExampleConfigurationLoads(t *testing.T) {
	if _, err := loadConfig("config.yaml.example"); err != nil {
		t.Fatal(err)
	}
}
func TestSenderDomainPolicy(t *testing.T) {
	c := testConfig(t)
	c.Vendors["novogene"].SenderDomains = []string{"novogene.com"}
	for _, tc := range []struct {
		domain  string
		allowed bool
	}{{"novogene.com", true}, {"delivery.novogene.com", true}, {"NOVOGENE.COM.", true}, {"evilnovogene.com", false}, {"", false}} {
		mail := delivery("1", "oss://bucket/data")
		mail.SenderDomain = tc.domain
		_, err := ClassifyAll(mail, c.Vendors)
		if (err == nil) != tc.allowed {
			t.Fatalf("%s allowed=%v error=%v", tc.domain, tc.allowed, err)
		}
	}
}

func TestInvalidStorageAddresses(t *testing.T) {
	for _, a := range []string{"obs://bucket/data", "oss://bucket/data\nkey=x", "oss://bucket/../x", "oss://bucket/%2e%2e/x", "oss://bucket/data?x=y", "https://evil.example/aliyuncs.com", "oss://bucket/data#fragment", "oss://bucket/$(id)"} {
		if _, err := normalizeAddress("novogene", a); err == nil {
			t.Fatalf("accepted %q", a)
		}
	}
	if _, err := ClassifyAll(delivery("1", "oss://bucket/good oss://bucket/../bad"), testConfig(t).Vendors); err == nil {
		t.Fatal("partially consumed malformed delivery")
	}
}
func TestStateErrorsAreNotSwallowed(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "directory")
	os.Mkdir(filename, 0700)
	if _, err := LoadState(filename); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}
func TestEmptyConfigLineDoesNotConsumeNextLine(t *testing.T) {
	for _, line := range []string{"oss-dir ", "oss-dir=", "oss-dir: ", "oss-dir=\"old\" # preserve"} {
		out, n := replaceOssDirLine(line+"\nother=keep\n", "oss-dir", "oss://bucket/new")
		if n != 1 || !strings.Contains(out, "\nother=keep\n") {
			t.Fatal(out, n)
		}
	}
	if _, n := replaceOssDirLine("oss-dir old\n", "oss-dir", "oss://bucket/new\nkey=bad"); n != 0 {
		t.Fatal("newline injection accepted")
	}
}
