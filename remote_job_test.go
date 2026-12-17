package main

import (
	"bufio"
	"crypto/md5"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Independent coreutils fixtures let the remote POSIX job run on macOS too.
// Production still requires GNU realpath/md5sum/flock/timeout on Linux.
func TestRemoteToolFixture(t *testing.T) {
	if os.Getenv("YUNZHUN_TEST_TOOL") != "1" {
		t.Skip("subprocess fixture")
	}
	args := os.Args
	for len(args) > 0 && args[0] != "--" {
		args = args[1:]
	}
	if len(args) < 3 {
		os.Exit(99)
	}
	tool := args[1]
	args = args[2:]
	switch tool {
	case "realpath":
		name := args[len(args)-1]
		absolute, err := filepath.Abs(name)
		if err != nil {
			os.Exit(1)
		}
		resolved, err := filepath.EvalSymlinks(absolute)
		if err != nil {
			parent := absolute
			var missing []string
			for {
				parentResolved, e := filepath.EvalSymlinks(parent)
				if e == nil {
					resolved = parentResolved
					for i := len(missing) - 1; i >= 0; i-- {
						resolved = filepath.Join(resolved, missing[i])
					}
					break
				}
				if filepath.Dir(parent) == parent {
					os.Exit(1)
				}
				missing = append(missing, filepath.Base(parent))
				parent = filepath.Dir(parent)
			}
		}
		fmt.Println(resolved)
		os.Exit(0)
	case "md5sum":
		f, err := os.Open(args[len(args)-1])
		if err != nil {
			os.Exit(1)
		}
		scanner := bufio.NewScanner(f)
		rc := 0
		for scanner.Scan() {
			line := scanner.Text()
			if len(line) < 35 {
				os.Exit(1)
			}
			name := line[34:]
			b, err := os.ReadFile(name)
			if err != nil {
				fmt.Printf("%s: FAILED open or read\n", name)
				rc = 1
				continue
			}
			actual := fmt.Sprintf("%x", md5.Sum(b))
			if actual != line[:32] {
				fmt.Printf("%s: FAILED\n", name)
				rc = 1
			} else {
				fmt.Printf("%s: OK\n", name)
			}
		}
		os.Exit(rc)
	}
	os.Exit(99)
}
func jobFixture(t *testing.T) (VendorServerCfg, *Task, string) {
	t.Helper()
	base := t.TempDir()
	data := filepath.Join(base, "data")
	scripts := filepath.Join(base, "scripts")
	tools := filepath.Join(base, "tools")
	for _, dir := range []string{data, scripts, tools} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, tool := range []string{"realpath", "md5sum"} {
		wrapper := "#!/bin/sh\nYUNZHUN_TEST_TOOL=1 GORACE=atexit_sleep_ms=0 exec " + shellQuote(os.Args[0]) + " -test.run=^TestRemoteToolFixture$ -- " + tool + " \"$@\"\n"
		if err := os.WriteFile(filepath.Join(tools, tool), []byte(wrapper), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	server := VendorServerCfg{Workdir: scripts, RunScript: "run.sh", DownloadRoot: data, MD5File: "MD5.txt", VerifySubdir: "."}
	return server, &Task{ID: digest("shell-test"), Vendor: "novogene", Address: "oss://bucket/data"}, data
}
func writeJobDownload(t *testing.T, s VendorServerCfg, contents, filename string) {
	t.Helper()
	manifest := fmt.Sprintf("%x  %s\n", md5.Sum([]byte("expected")), filename)
	script := "set -eu\ncd " + shellQuote(s.DownloadRoot) + "\n" + contents + "\nprintf '%s' " + shellQuote(manifest) + " > MD5.txt\n"
	if err := os.WriteFile(filepath.Join(s.Workdir, s.RunScript), []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
}
func runJob(t *testing.T, s VendorServerCfg, task *Task, id string) int {
	t.Helper()
	script, err := taskScript(task, s, task.Address, "config.txt", id)
	if err != nil {
		t.Fatal(err)
	}
	command, err := taskCommand(task, s, task.Address, "config.txt", id, 10)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("sh", "-n", "-c", command).CombinedOutput(); err != nil {
		t.Fatalf("invalid remote command: %v %s", err, out)
	}
	output, err := exec.Command("sh", "-c", script).CombinedOutput()
	t.Logf("remote job: %s", output)
	if err == nil {
		return 0
	}
	if exit, ok := err.(*exec.ExitError); ok {
		return exit.ExitCode()
	}
	t.Fatal(err)
	return -1
}
func TestRemoteJobQuarantinesBadFileAndRetryRepairsIt(t *testing.T) {
	s, task, data := jobFixture(t)
	writeJobDownload(t, s, "if ! test -e sample.fastq; then printf expected > sample.fastq; fi", "sample.fastq")
	os.WriteFile(filepath.Join(data, "sample.fastq"), []byte("corrupted"), 0600)
	if rc := runJob(t, s, task, "attempt1"); rc != 67 {
		t.Fatal(rc)
	}
	quarantined := filepath.Join(data, ".yunzhun", task.ID, "attempt1", "quarantine", "sample.fastq")
	b, err := os.ReadFile(quarantined)
	if err != nil || string(b) != "corrupted" {
		t.Fatal(string(b), err)
	}
	if rc := runJob(t, s, task, "attempt2"); rc != 0 {
		t.Fatal(rc)
	}
	if b, err := os.ReadFile(filepath.Join(resultDir(task, s, "attempt2"), "sample.fastq")); err != nil || string(b) != "expected" {
		t.Fatal(string(b), err)
	}
}
func TestRemoteJobCannotVerifyStaleManifest(t *testing.T) {
	s, task, data := jobFixture(t)
	os.WriteFile(filepath.Join(data, "MD5.txt"), []byte(fmt.Sprintf("%x  sample.fastq\n", md5.Sum([]byte("expected")))), 0600)
	os.WriteFile(filepath.Join(data, "sample.fastq"), []byte("expected"), 0600)
	os.WriteFile(filepath.Join(s.Workdir, s.RunScript), []byte("exit 0\n"), 0600)
	if rc := runJob(t, s, task, "stale"); rc != 66 {
		t.Fatal(rc)
	}
	if _, err := os.Stat(filepath.Join(data, ".yunzhun", task.ID, "stale", "previous-MD5.txt")); err != nil {
		t.Fatal(err)
	}
}
func TestRemoteJobPostprocessFailureIsNotSuccess(t *testing.T) {
	s, task, _ := jobFixture(t)
	writeJobDownload(t, s, "printf expected > sample.fastq", "sample.fastq")
	s.MD5CheckScript = filepath.Join(s.Workdir, "process.sh")
	os.WriteFile(s.MD5CheckScript, []byte("exit 1\n"), 0600)
	if rc := runJob(t, s, task, "process"); rc != 68 {
		t.Fatal(rc)
	}
}
func TestRemoteJobRejectsTraversalAndEscapingSymlinks(t *testing.T) {
	t.Run("manifest traversal", func(t *testing.T) {
		s, task, _ := jobFixture(t)
		writeJobDownload(t, s, "true", "../outside.fastq")
		if rc := runJob(t, s, task, "traversal"); rc != 65 {
			t.Fatal(rc)
		}
	})
	t.Run("symlink quarantine", func(t *testing.T) {
		s, task, data := jobFixture(t)
		outside := t.TempDir()
		os.WriteFile(filepath.Join(outside, "sample.fastq"), []byte("external"), 0600)
		if err := os.Symlink(outside, filepath.Join(data, "linked")); err != nil {
			t.Fatal(err)
		}
		writeJobDownload(t, s, "true", "linked/sample.fastq")
		if rc := runJob(t, s, task, "symlink"); rc != 65 {
			t.Fatal(rc)
		}
		b, err := os.ReadFile(filepath.Join(outside, "sample.fastq"))
		if err != nil || string(b) != "external" {
			t.Fatal(string(b), err)
		}
	})
}
func TestRemoteJobPreservesIndependentDeliveryResults(t *testing.T) {
	s, first, data := jobFixture(t)
	writeJobDownload(t, s, "printf expected > sample.fastq", "sample.fastq")
	if rc := runJob(t, s, first, "first"); rc != 0 {
		t.Fatal(rc)
	}
	second := &Task{ID: digest("second-project"), Vendor: "novogene", Address: "oss://bucket/other"}
	if rc := runJob(t, s, second, "second"); rc != 0 {
		t.Fatal(rc)
	}
	for _, entry := range []struct {
		task    *Task
		attempt string
	}{{first, "first"}, {second, "second"}} {
		base := resultDir(entry.task, s, entry.attempt)
		if b, err := os.ReadFile(filepath.Join(base, "sample.fastq")); err != nil || string(b) != "expected" {
			t.Fatal(string(b), err)
		}
		if _, err := os.Stat(filepath.Join(base, "MD5.txt")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(data, "sample.fastq")); !os.IsNotExist(err) {
		t.Fatal("verified data was left in shared staging")
	}
}
func TestBuiltinOSSDownloader(t *testing.T) {
	s, task, root := jobFixture(t)
	s.RunScript = ""
	s.Workdir = ""
	s.VerifySubdir = "project"
	s.Ossutil = filepath.Join(t.TempDir(), "fake ossutil")
	script := `#!/bin/sh
set -eu
[ "$#" -eq 4 ] && [ "$1" = cp ] && [ "$2" = -r ] && [ "$3" = oss://bucket/data/ ] || exit 1
mkdir -p "$4/project"
printf %s "$FIXTURE_DATA" > "$4/project/sample.fastq"
printf '%s  sample.fastq\n' 900150983cd24fb0d6963f7d28e17f72 > "$4/project/MD5.txt"
`
	if err := os.WriteFile(s.Ossutil, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FIXTURE_DATA", "invalid")
	if rc := runJob(t, s, task, "first"); rc != 67 {
		t.Fatal(rc)
	}
	if _, err := os.Stat(filepath.Join(root, "deliveries")); !os.IsNotExist(err) {
		t.Fatalf("published failed attempt: %v", err)
	}
	t.Setenv("FIXTURE_DATA", "abc")
	if rc := runJob(t, s, task, "second"); rc != 0 {
		t.Fatal(rc)
	}
	b, err := os.ReadFile(filepath.Join(resultDir(task, s, "second"), "sample.fastq"))
	if err != nil || string(b) != "abc" {
		t.Fatal(string(b), err)
	}
}

func TestOBSDownloadsToIsolatedResultDirectory(t *testing.T) {
	s, task, _ := jobFixture(t)
	task.Vendor = "xingyuan"
	task.Address = "obs://bucket/project"
	s.MD5File = ""
	s.DownloadRoot = ""
	s.Obsutil = filepath.Join(s.Workdir, "fake-obsutil")
	script := "#!/bin/sh\nset -eu\nmkdir -p project\nprintf obsdata > project/sample.fastq\n"
	if err := os.WriteFile(s.Obsutil, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if rc := runJob(t, s, task, "obs"); rc != 0 {
		t.Fatal(rc)
	}
	if b, err := os.ReadFile(filepath.Join(resultDir(task, s, "obs"), "project", "sample.fastq")); err != nil || string(b) != "obsdata" {
		t.Fatal(string(b), err)
	}
}

func TestRemoteCommandHoldsLockAcrossWholeJob(t *testing.T) {
	s, task, _ := jobFixture(t)
	cmd, err := taskCommand(task, s, task.Address, "config.txt", "lock-test", 60)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"flock -E 75 -n", "timeout --signal=TERM --kill-after=10s 60s sh -c", "md5sum -c", "quarantine", "download.log"} {
		if !strings.Contains(cmd, part) {
			t.Fatal("missing", part)
		}
	}
}
