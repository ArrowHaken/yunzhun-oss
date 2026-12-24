package main

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/url"
	"path"
	"regexp"
	"strings"
)

//go:embed scripts/download-oss.sh
var downloadOSS string

type StepResult struct {
	OutputDir       string
	StandardizedDir string
	Samples         []SampleCodeInfo
	OK              bool
	Retryable       bool
	Busy            bool
	DiskHold        bool
	Uncertain       bool
	Detail          string
}

func buildOssDirRe(key string) *regexp.Regexp {
	return regexp.MustCompile(`(?m)^([\t ]*` + regexp.QuoteMeta(key) + `(?:[\t ]*[=:][\t ]*|[\t ]+))([^\r\n]*)`)
}
func replaceOssDirLine(content, key, newVal string) (string, int) {
	if strings.ContainsAny(newVal, "\r\n\x00") {
		return content, 0
	}
	re := buildOssDirRe(key)
	count := 0
	out := re.ReplaceAllStringFunc(content, func(line string) string {
		m := re.FindStringSubmatch(line)
		value := strings.TrimSpace(m[2])
		comment := ""
		if strings.HasPrefix(value, "#") {
			comment = " " + value
			value = ""
		} else if i := strings.Index(value, " #"); i >= 0 {
			comment = value[i:]
			value = strings.TrimSpace(value[:i])
		}
		quote := ""
		if len(value) >= 2 && (value[0] == '\'' || value[0] == '"') && value[len(value)-1] == value[0] {
			quote = value[:1]
		}
		count++
		return m[1] + quote + newVal + quote + comment
	})
	return out, count
}
func attemptID() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
func verifyDir(s VendorServerCfg, address string) (string, error) {
	u, err := url.Parse(address)
	if err != nil {
		return "", err
	}
	sub := s.VerifySubdir
	if sub == "" || sub == "auto" {
		sub = "."
	}
	sub = strings.NewReplacer("{bucket}", u.Host, "{prefix}", strings.Trim(u.Path, "/"), "{basename}", path.Base(strings.TrimRight(u.Path, "/"))).Replace(sub)
	if !safeRelative(sub) || strings.ContainsAny(sub, "{}") {
		return "", errors.New("invalid resolved verify_subdir")
	}
	root := s.DownloadRoot
	if root == "" {
		root = s.Workdir
	}
	return path.Join(root, sub), nil
}
func executeTask(ctx context.Context, remote Remote, cfg *Config, t *Task) StepResult {
	vendor := cfg.Vendors[t.Vendor]
	if vendor == nil || !vendor.Enabled {
		return StepResult{Detail: "task vendor is disabled"}
	}
	address, err := normalizeAddress(t.Vendor, t.Address)
	if err != nil {
		return StepResult{Detail: err.Error()}
	}
	id, err := attemptID()
	if err != nil {
		return StepResult{Detail: err.Error()}
	}
	s := vendor.Server
	isOSSVendor := t.Vendor == "novogene" || t.Vendor == "jiema"
	var configName string
	if isOSSVendor && s.Ossutil == "" {
		template, err := remote.ReadFile(ctx, path.Join(s.Workdir, s.TemplateConfig))
		if err != nil {
			return commandError(err)
		}
		content, n := replaceOssDirLine(template, s.OssDirKey, address)
		if n != 1 {
			return StepResult{Detail: fmt.Sprintf("template must have exactly one active %s key; got %d", s.OssDirKey, n)}
		}
		configName = "config-" + t.ID[:16] + "-" + id + ".txt"
		if err = remote.WriteFile(ctx, path.Join(s.Workdir, configName), content); err != nil {
			return commandError(err)
		}
	}
	if t.Vendor == "haplox" {
		if t.Creds == nil || t.Creds.RayHost == "" || t.Creds.RayPort == 0 || t.Creds.RayUser == "" || t.Creds.RayPassword == "" || t.Creds.RayRemoteDir == "" {
			return StepResult{Detail: "haplox task missing transient rayfile credentials; re-run with -retry-failed to re-parse email"}
		}
		if !hostAllowed(s.AllowedHosts, t.Creds.RayHost) {
			return StepResult{Detail: fmt.Sprintf("haplox host %q is not in allowed_hosts", t.Creds.RayHost)}
		}
	}
	command, err := taskCommandWithRuntime(t, s, cfg.Runtime, address, configName, id, cfg.Runtime.CommandTimeoutSec)
	if err != nil {
		return StepResult{Detail: err.Error()}
	}
	result, err := remote.Run(ctx, command, cfg.Runtime.CommandTimeoutSec+30)
	if err != nil {
		return commandError(err)
	}
	if result == nil {
		return StepResult{Uncertain: true, Detail: "remote command returned no status"}
	}
	detail := fmt.Sprintf("task=%s attempt=%s rc=%d\n%s\n%s", t.ID, id, result.RC, result.Stdout, result.Stderr)
	switch result.RC {
	case 0:
		outDir := resultDir(t, s, id)
		step := StepResult{OK: true, OutputDir: outDir, Detail: detail}
		if s.AutoRename {
			stdDir, samples, renameErr := runRemoteAutoRename(ctx, remote, t, outDir)
			if renameErr != nil {
				return StepResult{Detail: detail + "\nauto-rename failed: " + renameErr.Error()}
			}
			step.StandardizedDir = stdDir
			step.Samples = samples
		}
		return step
	case 75:
		return StepResult{Busy: true, Detail: detail + "\nshared download directory is locked"}
	case 67, 70:
		return StepResult{Retryable: true, Detail: detail}
	case 71:
		return StepResult{DiskHold: true, Detail: detail + "\ndisk free space or root usage quota exceeded; clean up before retrying"}
	case 124, 137:
		return StepResult{Uncertain: true, Detail: detail + "\nremote timeout; a future attempt must acquire the same lock"}
	default:
		return StepResult{Detail: detail}
	}
}

func runRemoteAutoRename(ctx context.Context, remote Remote, t *Task, deliveryDir string) (string, []SampleCodeInfo, error) {
	listCmd := fmt.Sprintf("cd -- %s && find . -type f ! -path './standardized/*' | sed 's|^\\./||' | sort", shellQuote(deliveryDir))
	res, err := remote.Run(ctx, listCmd, 120)
	if err != nil {
		return "", nil, err
	}
	if res == nil || res.RC != 0 {
		return "", nil, fmt.Errorf("list delivered files failed")
	}
	var files []string
	for _, line := range strings.Split(res.Stdout, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			files = append(files, line)
		}
	}
	entries, skipped, err := BuildRenamePlan(files)
	if err != nil {
		return "", nil, err
	}
	if len(entries) == 0 {
		return "", nil, nil
	}
	manifest := RenameManifest{
		Version:      1,
		TaskID:       t.ID,
		Vendor:       t.Vendor,
		SourceURI:    t.Address,
		DeliveryDir:  deliveryDir,
		Entries:      entries,
		SkippedFiles: skipped,
	}
	script, err := buildRenameSymlinkScript(deliveryDir, manifest)
	if err != nil {
		return "", nil, err
	}
	applyRes, err := remote.Run(ctx, script, 120)
	if err != nil {
		return "", nil, err
	}
	if applyRes == nil || applyRes.RC != 0 {
		stderr := ""
		if applyRes != nil {
			stderr = applyRes.Stderr
		}
		return "", nil, fmt.Errorf("apply rename symlinks failed: %s", stderr)
	}
	seen := map[string]bool{}
	var samples []SampleCodeInfo
	for _, e := range entries {
		if e.CodeInfo != nil && !seen[e.CodeInfo.RawID] {
			seen[e.CodeInfo.RawID] = true
			samples = append(samples, *e.CodeInfo)
		}
	}
	return path.Join(deliveryDir, "standardized"), samples, nil
}

func commandError(err error) StepResult {
	return StepResult{Uncertain: errors.Is(err, ErrRemoteUncertain), Detail: err.Error()}
}

// Each attempt holds one server-side flock across downloading, verification and quarantine.
// GNU timeout bounds the remote process even after a controller disconnects.
func resultDir(t *Task, s VendorServerCfg, id string) string {
	root := s.DownloadRoot
	if root == "" {
		root = s.Workdir
	}
	return path.Join(root, "deliveries", t.ID, id)
}

func taskScript(t *Task, s VendorServerCfg, address, configName, id string) (string, error) {
	return taskScriptWithRuntime(t, s, RuntimeCfg{}, address, configName, id)
}

func isSafeTaskSegment(id string) bool {
	if len(id) < 8 || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func writeStaleAttemptCleanupScript(job *strings.Builder, s VendorServerCfg, taskID string) {
	if !s.CleanupFailedIncoming || !isSafeTaskSegment(taskID) {
		return
	}
	qTask := shellQuote(taskID)
	fmt.Fprintf(job, "  for old_inc in \"$root/.yunzhun/\"%s/*/incoming; do if [ -e \"$old_inc\" ]; then rm -rf -- \"$old_inc\" 2>/dev/null || true; fi; done\n", qTask)
	fmt.Fprintf(job, "  for old_att in \"$root/deliveries/\"%s/*; do if [ -d \"$old_att\" ] && [ \"$(realpath -m -- \"$old_att\")\" != \"$actual_destination\" ]; then rm -rf -- \"$old_att\" 2>/dev/null || true; fi; done\n", qTask)
}

func taskDiskNeedGB(rt RuntimeCfg, estimatedGB float64) int {
	factor := rt.SizeSafetyFactor
	if factor <= 0 {
		factor = 1.5
	}
	if estimatedGB > 0 {
		return int(math.Ceil(estimatedGB * factor))
	}
	return 0
}

// diskAutoResumeThreshold returns (minAvailGB, maxUsedLimitGB) required to auto-resume
// a disk-held task with hysteresis so it never bounces around the MinFreeGB floor:
//   - Production (MinFreeGB >= 500): MinFreeGB + needGB + 100GB (or MinFreeGB + 300GB when estimatedGB <= 0)
//   - Small test configs (0 < MinFreeGB < 500): MinFreeGB + needGB + max(1, MinFreeGB/10)
func diskAutoResumeThreshold(rt RuntimeCfg, estimatedGB float64) (minAvailGB int, maxUsedLimitGB int) {
	needGB := taskDiskNeedGB(rt, estimatedGB)
	if rt.MinFreeGB > 0 {
		buf := 100
		if estimatedGB <= 0 {
			buf = 300
		}
		if rt.MinFreeGB < 500 {
			buf = rt.MinFreeGB / 10
			if buf < 1 {
				buf = 1
			}
		}
		minAvailGB = rt.MinFreeGB + needGB + buf
	}
	if rt.MaxRootUsageGB > 0 {
		buf := 100
		if rt.MaxRootUsageGB < 500 {
			buf = rt.MaxRootUsageGB / 10
			if buf < 1 {
				buf = 1
			}
		}
		maxUsedLimitGB = rt.MaxRootUsageGB - needGB - buf
		if maxUsedLimitGB < 0 {
			maxUsedLimitGB = 0
		}
	}
	return minAvailGB, maxUsedLimitGB
}

var requiredDiskGBRe = regexp.MustCompile(`(?i)required\s*>=\s*(\d+)\s*G`)

func diskAutoResumeThresholdForTask(rt RuntimeCfg, t *Task) (minAvailGB int, maxUsedLimitGB int) {
	var est float64
	if t != nil {
		est = t.EstimatedGB
	}
	minAvailGB, maxUsedLimitGB = diskAutoResumeThreshold(rt, est)
	if t != nil && t.Error != "" {
		if m := requiredDiskGBRe.FindStringSubmatch(t.Error); len(m) == 2 {
			var req int
			if _, err := fmt.Sscanf(m[1], "%d", &req); err == nil && req > 0 {
				buf := 100
				if rt.MinFreeGB > 0 && rt.MinFreeGB < 500 {
					buf = rt.MinFreeGB / 10
					if buf < 1 {
						buf = 1
					}
				}
				if req+buf > minAvailGB {
					minAvailGB = req + buf
				}
			}
		}
	}
	return minAvailGB, maxUsedLimitGB
}

func writeDiskGuardScript(job *strings.Builder, rt RuntimeCfg, estimatedGB float64) {
	if rt.MinFreeGB <= 0 && rt.MaxRootUsageGB <= 0 {
		return
	}
	needGB := taskDiskNeedGB(rt, estimatedGB)
	fmt.Fprintf(job, "need_gb=%d\n", needGB)
	if rt.MinFreeGB > 0 {
		fmt.Fprintf(job, "avail_gb=$(df -BG --output=avail \"$root\" | tail -n 1 | tr -dc '0-9')\n")
		fmt.Fprintf(job, "if [ -z \"$avail_gb\" ] || [ \"$avail_gb\" -lt %d ]; then echo \"insufficient free disk space on $root: avail=${avail_gb:-?}G, required>=%dG\" >&2; exit 71; fi\n",
			rt.MinFreeGB+needGB, rt.MinFreeGB+needGB)
	}
	if rt.MaxRootUsageGB > 0 {
		fmt.Fprintf(job, "used_gb=$(du -sBG \"$root\" | awk '{gsub(/[^0-9]/,\"\",$1); print $1}')\n")
		fmt.Fprintf(job, "if [ -n \"$used_gb\" ] && [ $((used_gb + need_gb)) -gt %d ]; then echo \"download_root usage quota exceeded: used=${used_gb}G + need=${need_gb}G > limit=%dG\" >&2; exit 71; fi\n",
			rt.MaxRootUsageGB, rt.MaxRootUsageGB)
	}
}

func taskScriptWithRuntime(t *Task, s VendorServerCfg, rt RuntimeCfg, address, configName, id string) (string, error) {
	root := s.DownloadRoot
	if root == "" {
		root = s.Workdir
	}
	destination := resultDir(t, s, id)
	metadata := path.Join(root, ".yunzhun", t.ID, id)
	useIncoming := s.Ossutil != "" || t.Vendor == "haplox" || t.Vendor == "skyseq"
	incomingDir := path.Join(metadata, "incoming")

	verifySettings := s
	if useIncoming {
		verifySettings.DownloadRoot = incomingDir
	} else if t.Vendor == "xingyuan" {
		verifySettings.DownloadRoot = destination
	}
	verify, err := verifyDir(verifySettings, address)
	if err != nil {
		return "", err
	}

	var job strings.Builder
	job.WriteString("set -eu\numask 077\nexport LC_ALL=C\n")
	fmt.Fprintf(&job, "meta=%s\nverify=%s\ndestination=%s\nmkdir -p -- \"$meta\" \"$verify\"\n", shellQuote(metadata), shellQuote(verify), shellQuote(destination))
	// The metadata and verify directory must not escape the configured root through symlinks.
	fmt.Fprintf(&job, "root=$(realpath -- %s)\nactual=$(realpath -- \"$verify\")\nactual_meta=$(realpath -- \"$meta\")\nactual_destination=$(realpath -m -- \"$destination\")\ncase \"$actual/\" in \"$root/\"*) ;; *) exit 65 ;; esac\ncase \"$actual_meta/\" in \"$root/.yunzhun/\"*) ;; *) exit 65 ;; esac\ncase \"$actual_destination/\" in \"$root/deliveries/\"*) ;; *) exit 65 ;; esac\n", shellQuote(root))

	// Pre-download disk free-space & root-quota guard.
	writeDiskGuardScript(&job, rt, t.EstimatedGB)

	if s.MD5File != "" && s.VerifySubdir != "auto" {
		fmt.Fprintf(&job, "manifest=%s\nif test -L \"$verify/$manifest\"; then echo 'symlink manifest rejected' >&2; exit 65; fi\nif test -e \"$verify/$manifest\"; then mv -- \"$verify/$manifest\" \"$meta/previous-MD5.txt\"; fi\n", shellQuote(s.MD5File))
	}
	if t.Vendor == "xingyuan" {
		job.WriteString("mkdir -p -- \"$destination\"\ncd -- \"$destination\"\n")
	} else if t.Vendor == "haplox" || t.Vendor == "skyseq" {
		fmt.Fprintf(&job, "incoming=%s\nmkdir -p -- \"$incoming\"\ncd -- \"$meta\"\n", shellQuote(incomingDir))
	} else if s.Ossutil == "" {
		fmt.Fprintf(&job, "cd -- %s\n", shellQuote(s.Workdir))
	}

	cleanupIncoming := ""
	if s.CleanupFailedIncoming && useIncoming {
		cleanupIncoming = fmt.Sprintf("rm -rf -- %s; ", shellQuote(incomingDir))
		fmt.Fprintf(&job, "incoming_cleanup_dir=%s\ntrap 'rc=$?; if [ \"$rc\" -ne 0 ] && [ -n \"$incoming_cleanup_dir\" ]; then rm -rf -- \"$incoming_cleanup_dir\" 2>/dev/null || true; fi' EXIT\n", shellQuote(incomingDir))
	}

	download := ""
	switch {
	case s.Ossutil != "":
		job.WriteString("cd -- \"$meta\"\n")
		if s.OssutilConfig != "" {
			download = "sh -c " + shellQuote(downloadOSS) + " download-oss " + remotePath(s.Ossutil) + " " + shellQuote(address) + " " + shellQuote(incomingDir) + " " + remotePath(s.OssutilConfig)
		} else {
			download = "sh -c " + shellQuote(downloadOSS) + " download-oss " + remotePath(s.Ossutil) + " " + shellQuote(address) + " " + shellQuote(incomingDir)
		}
	case t.Vendor == "novogene" || t.Vendor == "jiema":
		download = "sh " + shellQuote(s.RunScript) + " " + shellQuote(configName)
	case t.Vendor == "xingyuan":
		obsPrefix := strings.TrimRight(address, "/") + "/"
		epFlag := ""
		obsEP := strings.TrimSpace(s.ObsEndpoint)
		if t.Creds != nil && strings.TrimSpace(t.Creds.OBSEndpoint) != "" {
			obsEP = strings.TrimSpace(t.Creds.OBSEndpoint)
		}
		if obsEP != "" {
			epFlag = " -e " + shellQuote(obsEP)
		}
		if s.UseMailCredentials && t.Creds != nil && t.Creds.OBSAccessKey != "" && t.Creds.OBSSecretKey != "" {
			fmt.Fprintf(&job, "obs_ak=%s\nobs_sk=%s\n", shellQuote(t.Creds.OBSAccessKey), shellQuote(t.Creds.OBSSecretKey))
			download = remotePath(s.Obsutil) + " cp -r " + shellQuote(obsPrefix) + " ./ -f" + epFlag + " -i \"$obs_ak\" -k \"$obs_sk\""
		} else {
			download = remotePath(s.Obsutil) + " cp -r " + shellQuote(obsPrefix) + " ./ -f" + epFlag
		}
	case t.Vendor == "haplox":
		if t.Creds == nil || t.Creds.RayHost == "" || t.Creds.RayPort == 0 || t.Creds.RayUser == "" || t.Creds.RayPassword == "" || t.Creds.RayRemoteDir == "" {
			return "", errors.New("haplox missing rayfile credentials")
		}
		fmt.Fprintf(&job, "ray_pass=%s\n", shellQuote(t.Creds.RayPassword))
		download = fmt.Sprintf("%s -a %s -P %d -u %s -w \"$ray_pass\" -no-meta -symbolic-links follow -retry 30 -retrytimeout 30 -o download -s %s -d %s",
			remotePath(s.Rayfile), shellQuote(t.Creds.RayHost), t.Creds.RayPort, shellQuote(t.Creds.RayUser), shellQuote(t.Creds.RayRemoteDir), shellQuote(incomingDir))
	case t.Vendor == "skyseq":
		tosPrefix := strings.TrimRight(address, "/") + "/"
		tosConfCheck := "\"$HOME/.tosutilconfig\""
		confFlag := ""
		if strings.TrimSpace(s.TosutilConfig) != "" {
			tosConfCheck = remotePath(s.TosutilConfig)
			confFlag = " -conf=" + remotePath(s.TosutilConfig)
		}
		// CRITICAL (verified on Yunzhun master01): tosutil exits 0 with "Warn: Please set ak in the configuration file!"
		// when .tosutilconfig is a blank auto-generated template; reject blank/missing config explicitly before running!
		fmt.Fprintf(&job, "if [ ! -s %s ] || grep -q 'Provide your access key' %s 2>/dev/null; then echo 'tosutil credentials not configured in .tosutilconfig (still blank template)' >&2; exit 72; fi\n", tosConfCheck, tosConfCheck)
		download = fmt.Sprintf("(%s cp %s %s -r%s && ! grep -q 'Please set ak in the configuration file' \"$meta/download.log\")",
			remotePath(s.Tosutil), shellQuote(tosPrefix), shellQuote(incomingDir), confFlag)
	default:
		return "", fmt.Errorf("unsupported vendor %s", t.Vendor)
	}

	fmt.Fprintf(&job, "if %s >\"$meta/download.log\" 2>&1; then :; else %secho \"download failed; see $meta/download.log\" >&2; exit 70; fi\n", download, cleanupIncoming)

	if s.MD5File == "" {
		if t.Vendor == "haplox" || t.Vendor == "skyseq" {
			// Publish incoming directory atomically into isolated destination.
			job.WriteString("mkdir -p -- \"$(dirname -- \"$destination\")\"\nif test -e \"$destination\"; then echo 'result destination already exists' >&2; exit 65; fi\nmv -- \"$incoming\" \"$destination\"\n")
		}
		writeStaleAttemptCleanupScript(&job, s, t.ID)
		job.WriteString("echo 'download completed (no checksum manifest configured)'\nexit 0\n")
		return job.String(), nil
	}

	if s.VerifySubdir == "auto" {
		writeAutoMultiDirMD5Script(&job, s, t.ID, verifySettings.DownloadRoot, t.Vendor != "xingyuan", cleanupIncoming)
		return job.String(), nil
	}

	// Legacy / explicit single verify_subdir checksum flow (preserved verbatim for backward compatibility).
	job.WriteString(`cd -- "$verify"
if test ! -s "$manifest" || test -L "$manifest"; then echo 'fresh nonempty checksum manifest was not downloaded' >&2; exit 66; fi
# Accept ordinary GNU md5sum manifests only; reject traversal and escaped/control filenames.
if ! LC_ALL=C awk '
length($0)<35 || substr($0,1,32) !~ /^[[:xdigit:]]+$/ || substr($0,33,1)!=" " || (substr($0,34,1)!=" " && substr($0,34,1)!="*") {bad=1}
{p=substr($0,35); if(p=="" || p ~ /^\// || p ~ /(^|\/)\.\.(\/|$)/ || p ~ /[[:cntrl:]\\]/ || seen[p]++) bad=1; count++}
END {exit (bad || count==0)}' "$manifest"; then echo 'invalid checksum manifest' >&2; exit 65; fi
# Validate each resolved file before reading or moving it.
while IFS= read -r line; do
  file=$(printf '%s\n' "$line" | cut -c35-)
  resolved=$(realpath -m -- "$file")
  case "$resolved" in "$actual/"*) ;; *) echo 'manifest file outside delivery directory' >&2; exit 65 ;; esac
done <"$manifest"
md5_rc=0
LC_ALL=C md5sum -c -- "$manifest" >"$meta/md5.log" 2>&1 || md5_rc=$?
process_rc=0
`)
	if s.MD5CheckScript != "" {
		fmt.Fprintf(&job, "sh %s \"$meta/md5.log\" >\"$meta/process-md5.log\" 2>&1 || process_rc=$?\n", remotePath(s.MD5CheckScript))
	}
	job.WriteString(`if test "$md5_rc" -eq 0 && ! grep -q ': FAILED' "$meta/md5.log" && grep -q ': OK$' "$meta/md5.log"; then
  if test "$process_rc" -ne 0; then echo 'process_md5.sh failed' >&2; exit 68; fi
`)
	if t.Vendor != "xingyuan" {
		job.WriteString(`  # Publish only verified files in an isolated delivery directory; never reuse another task's output.
  stage="$meta/result"
  mkdir -p -- "$stage"
  while IFS= read -r line; do
    file=$(printf '%s\n' "$line" | cut -c35-)
    mkdir -p -- "$stage/$(dirname -- "$file")"
    mv -- "$file" "$stage/$file"
  done <"$manifest"
  mkdir -p -- "$stage/$(dirname -- "$manifest")" "$(dirname -- "$destination")"
  cp -- "$manifest" "$stage/$manifest"
  if test -e "$destination"; then echo 'result destination already exists' >&2; exit 65; fi
  mv -- "$stage" "$destination"
`)
	}
	writeStaleAttemptCleanupScript(&job, s, t.ID)
	job.WriteString(`  echo "verified; result: $destination; logs: $meta"
  exit 0
fi
# Move damaged files aside so a downloader that skips existing files must fetch them again.
while IFS= read -r line; do
  case "$line" in
    *': FAILED')
      file=${line%': FAILED'}
      resolved=$(realpath -m -- "$file")
      case "$resolved" in "$actual/"*) ;; *) echo 'quarantine path outside delivery directory' >&2; exit 65 ;; esac
      if test -e "$file" || test -L "$file"; then
        mkdir -p -- "$meta/quarantine/$(dirname -- "$file")"
        mv -- "$file" "$meta/quarantine/$file"
      fi
      ;;
  esac
done <"$meta/md5.log"
`)
	if cleanupIncoming != "" {
		job.WriteString(cleanupIncoming + "\n")
	}
	job.WriteString(`echo "checksum failed; logs and quarantined files: $meta" >&2
exit 67
`)
	return job.String(), nil
}

// writeAutoMultiDirMD5Script discovers MD5 manifests either at the delivery root or across
// per-sample subdirectories (Q2.3: Xingyuan at root, Novogene in subdirectories), verifies
// every manifest strictly, quarantines damaged files, and publishes verified files atomically.
func writeAutoMultiDirMD5Script(job *strings.Builder, s VendorServerCfg, taskID, scanRoot string, publishFromStage bool, cleanupIncoming string) {
	fmt.Fprintf(job, "scan_root=$(realpath -- %s)\nmanifest_name=%s\n", shellQuote(scanRoot), shellQuote(path.Base(s.MD5File)))
	job.WriteString(`find "$scan_root" -type f -iname "$manifest_name" | sort > "$meta/manifests.list"
if test ! -s "$meta/manifests.list"; then
  # Haplox deliveries store per-file checksums under <batch>/MD5/<file>.fastq.gz.md5; synthesize <batch>/MD5.txt before verification.
  find "$scan_root" -type f -iname "*.md5" | sort > "$meta/perfile-md5.list"
  if test -s "$meta/perfile-md5.list"; then
    while IFS= read -r pf; do
      if test -L "$pf" || test ! -s "$pf"; then
        echo "invalid or symlink per-file md5: $pf" >&2
        exit 65
      fi
      pf_dir=$(dirname -- "$pf")
      pf_base=$(basename -- "$pf_dir")
      case "$pf_base" in
        MD5|md5) target_dir=$(dirname -- "$pf_dir") ;;
        *)       target_dir="$pf_dir" ;;
      esac
      actual_tdir=$(realpath -- "$target_dir")
      case "$actual_tdir/" in "$scan_root/"*|"$scan_root/") ;; *) echo 'per-file md5 target outside delivery root' >&2; exit 65 ;; esac
      tr -d '\r' < "$pf" | awk '/^[[:space:]]*$/ {next} {print}' >> "$actual_tdir/$manifest_name"
    done < "$meta/perfile-md5.list"
    find "$scan_root" -type f -iname "$manifest_name" | sort > "$meta/manifests.list"
  fi
fi
if test ! -s "$meta/manifests.list"; then
  echo 'no checksum manifest discovered under delivery directory' >&2
  exit 66
fi
: > "$meta/md5.log"
: > "$meta/verified-paths.list"
overall_md5_rc=0
manifest_idx=0
while IFS= read -r mpath; do
  if test -L "$mpath" || test ! -s "$mpath"; then
    echo "invalid or symlink manifest: $mpath" >&2
    exit 65
  fi
  mdir=$(dirname -- "$mpath")
  actual_mdir=$(realpath -- "$mdir")
  case "$actual_mdir/" in "$scan_root/"*) ;; *) echo 'manifest outside delivery root' >&2; exit 65 ;; esac
  manifest_idx=$((manifest_idx + 1))
  clean_m="$meta/clean-md5-$manifest_idx.txt"
  tr -d '\r' < "$mpath" | awk 'NR==1 && tolower($0) ~ /^(md5(value|sum)?[[:space:]]+(file(name)?|path)|(file(name)?|path)[[:space:]]+md5(value|sum)?)$/ {next} /^[[:space:]]*$/ {next} {print}' > "$clean_m"
  if ! LC_ALL=C awk '
length($0)<35 || substr($0,1,32) !~ /^[[:xdigit:]]+$/ || substr($0,33,1)!=" " || (substr($0,34,1)!=" " && substr($0,34,1)!="*") {bad=1}
{p=substr($0,35); if(p=="" || p ~ /^\// || p ~ /(^|\/)\.\.(\/|$)/ || p ~ /[[:cntrl:]\\]/ || seen[p]++) bad=1; count++}
END {exit (bad || count==0)}' "$clean_m"; then
    echo "invalid checksum manifest syntax: $mpath" >&2
    exit 65
  fi
  cd -- "$actual_mdir"
  pending_m="$meta/pending-md5-$manifest_idx.txt"
  : > "$pending_m"
  while IFS= read -r line; do
    file=$(printf '%s\n' "$line" | cut -c35-)
    resolved=$(realpath -m -- "$file")
    case "$resolved" in "$actual_mdir/"*) ;; *) echo 'manifest file outside manifest directory' >&2; exit 65 ;; esac
    if ! grep -qxF -- "$resolved" "$meta/verified-paths.list"; then
      printf '%s\n' "$line" >> "$pending_m"
    fi
  done <"$clean_m"
  if test ! -s "$pending_m"; then
    continue
  fi
  cur_log="$meta/md5-$manifest_idx.log"
  m_rc=0
  LC_ALL=C md5sum -c -- "$pending_m" >"$cur_log" 2>&1 || m_rc=$?
  cat "$cur_log" >> "$meta/md5.log"
  if test "$m_rc" -ne 0 || grep -q ': FAILED' "$cur_log" || ! grep -q ': OK$' "$cur_log"; then
    overall_md5_rc=1
    rel_dir="${actual_mdir#"$scan_root"}"
    rel_dir="${rel_dir#/}"
    while IFS= read -r line; do
      case "$line" in
        *': FAILED')
          file=${line%': FAILED'}
          resolved=$(realpath -m -- "$file")
          case "$resolved" in "$actual_mdir/"*) ;; *) echo 'quarantine path outside directory' >&2; exit 65 ;; esac
          if test -e "$file" || test -L "$file"; then
            qtarget="$meta/quarantine/${rel_dir:+$rel_dir/}$file"
            mkdir -p -- "$(dirname -- "$qtarget")"
            mv -- "$file" "$qtarget"
          fi
          ;;
      esac
    done <"$cur_log"
  else
    while IFS= read -r line; do
      file=$(printf '%s\n' "$line" | cut -c35-)
      realpath -m -- "$file" >> "$meta/verified-paths.list"
    done <"$pending_m"
  fi
done <"$meta/manifests.list"
process_rc=0
`)
	if s.MD5CheckScript != "" {
		fmt.Fprintf(job, "sh %s \"$meta/md5.log\" >\"$meta/process-md5.log\" 2>&1 || process_rc=$?\n", remotePath(s.MD5CheckScript))
	}
	job.WriteString(`if test "$overall_md5_rc" -eq 0 && ! grep -q ': FAILED' "$meta/md5.log" && grep -q ': OK$' "$meta/md5.log"; then
  if test "$process_rc" -ne 0; then echo 'process_md5.sh failed' >&2; exit 68; fi
`)
	if publishFromStage {
		job.WriteString(`  stage="$meta/result"
  mkdir -p -- "$stage"
  p_idx=0
  while IFS= read -r mpath; do
    p_idx=$((p_idx + 1))
    clean_m="$meta/clean-md5-$p_idx.txt"
    actual_mdir=$(realpath -- "$(dirname -- "$mpath")")
    rel_dir="${actual_mdir#"$scan_root"}"
    rel_dir="${rel_dir#/}"
    cd -- "$actual_mdir"
    while IFS= read -r line; do
      file=$(printf '%s\n' "$line" | cut -c35-)
      target="$stage/${rel_dir:+$rel_dir/}$file"
      mkdir -p -- "$(dirname -- "$target")"
      if test -e "$file"; then
        mv -- "$file" "$target"
      elif test ! -e "$target"; then
        echo "missing verified file during publish: $file" >&2
        exit 67
      fi
    done <"$clean_m"
    mtarget="$stage/${rel_dir:+$rel_dir/}$(basename -- "$mpath")"
    mkdir -p -- "$(dirname -- "$mtarget")"
    cp -- "$mpath" "$mtarget"
  done <"$meta/manifests.list"
  mkdir -p -- "$(dirname -- "$destination")"
  if test -e "$destination"; then echo 'result destination already exists' >&2; exit 65; fi
  mv -- "$stage" "$destination"
`)
	}
	writeStaleAttemptCleanupScript(job, s, taskID)
	job.WriteString(`  echo "verified (auto multi-manifest); result: $destination; logs: $meta"
  exit 0
fi
`)
	if cleanupIncoming != "" {
		job.WriteString(cleanupIncoming + "\n")
	}
	job.WriteString(`echo "checksum failed (auto multi-manifest); logs and quarantined files: $meta" >&2
exit 67
`)
}

func taskCommand(t *Task, s VendorServerCfg, address, configName, id string, budget int) (string, error) {
	return taskCommandWithRuntime(t, s, RuntimeCfg{}, address, configName, id, budget)
}

func taskCommandWithRuntime(t *Task, s VendorServerCfg, rt RuntimeCfg, address, configName, id string, budget int) (string, error) {
	job, err := taskScriptWithRuntime(t, s, rt, address, configName, id)
	if err != nil {
		return "", err
	}
	root := s.DownloadRoot
	if root == "" {
		root = s.Workdir
	}
	// flock's descriptor stays inherited by descendants, so orphaned work continues to exclude another attempt.
	preflight := "command -v flock >/dev/null && command -v timeout >/dev/null && command -v realpath >/dev/null"
	if s.Ossutil != "" {
		preflight += " && command -v " + remotePath(s.Ossutil) + " >/dev/null"
	}
	if t.Vendor == "haplox" && s.Rayfile != "" {
		preflight += " && command -v " + remotePath(s.Rayfile) + " >/dev/null"
	}
	if s.MD5File != "" {
		preflight += " && command -v md5sum >/dev/null && command -v awk >/dev/null"
	}
	lockfile := path.Join(root, ".yunzhun", "download.lock")
	return fmt.Sprintf("umask 077; %s || exit 69; mkdir -p -- %s && flock -E 75 -n %s timeout --signal=TERM --kill-after=10s %ds sh -c %s", preflight, shellQuote(path.Dir(lockfile)), shellQuote(lockfile), budget, shellQuote(job)), nil
}
