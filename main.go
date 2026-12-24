package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/joho/godotenv"
)

type MailSource interface {
	Fetch(func(string, uint32) bool) ([]*Mail, error)
	MarkSeen(string) error
	Validity() uint32
	Close()
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := runCLI(ctx, os.Args[1:]); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}
func runCLI(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("yunzhun-oss", flag.ContinueOnError)
	configPath := flags.String("c", "config.yaml", "configuration file")
	dryFlag := flags.Bool("dry-run", false, "preview without SSH, state changes, or mail acknowledgement")
	execute := flags.Bool("execute", false, "execute even when runtime.dry_run is true")
	retryFailed := flags.Bool("retry-failed", false, "reset failed/blocked task retry budgets")
	analysisOnly := flags.Bool("analysis-only", false, "run Phase B sample assembly, SGE scheduling, and status sync without mailbox polling")
	ignoreWindow := flags.Bool("ignore-window", false, "bypass analysis.dispatch_window restriction")
	retryAnalysis := flags.Bool("retry-analysis", false, "reset failed/blocked Phase B sample groups")
	onlyUIDFlag := flags.String("only-uid", "", "optional comma-separated IMAP UID allowlist for targeted single-mail verification")
	markBaseline := flags.Bool("mark-baseline", false, "scan mailbox and record current historical messages as baseline without creating download tasks")
	sendNotify := flags.String("send-notify", "", "explicitly send completion notification email for finished batch ('all' or task ID prefix / mail UID)")
	finalizeTask := flags.String("finalize-task", "", "finalize an already-verified remote delivery directory ('<taskIDPrefix>=<absDeliveryDir>')")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() > 0 {
		return errors.New("unexpected positional arguments")
	}
	if *dryFlag && *execute {
		return errors.New("-dry-run and -execute are mutually exclusive")
	}
	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	if *dryFlag {
		cfg.Runtime.DryRun = true
	}
	if *execute {
		cfg.Runtime.DryRun = false
	}
	if cfg.Runtime.EnvFile != "" {
		if err = godotenv.Load(cfg.Runtime.EnvFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("env_file: %w", err)
		}
	}
	if cfg.Runtime.LogFile != "" {
		if err = os.MkdirAll(filepath.Dir(cfg.Runtime.LogFile), 0700); err != nil {
			return err
		}
		f, err := os.OpenFile(cfg.Runtime.LogFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		defer f.Close()
		old := log.Writer()
		log.SetOutput(io.MultiWriter(os.Stderr, f))
		defer log.SetOutput(old)
	}
	connect := func() (Remote, error) { return NewSSH(ctx, cfg.SSH, os.Getenv(cfg.SSH.PasswordEnv)) }
	if strings.TrimSpace(*finalizeTask) != "" {
		prefix, delivDir, ok := strings.Cut(strings.TrimSpace(*finalizeTask), "=")
		prefix, delivDir = strings.TrimSpace(prefix), strings.TrimSpace(delivDir)
		if !ok || prefix == "" || !strings.HasPrefix(delivDir, "/") {
			return errors.New("-finalize-task expects '<taskIDPrefix>=<absoluteRemoteDeliveryDir>'")
		}
		if cfg.Runtime.DryRun {
			return errors.New("-finalize-task requires -execute")
		}
		unlock, err := acquireLock(cfg.Runtime.StateFile + ".lock")
		if err != nil {
			return err
		}
		defer unlock()
		dlState, err := LoadState(cfg.Runtime.StateFile)
		if err != nil {
			return err
		}
		var target *Task
		for id, t := range dlState.Tasks {
			if id == prefix || strings.HasPrefix(id, prefix) {
				if target != nil {
					return fmt.Errorf("ambiguous task prefix %q", prefix)
				}
				target = t
			}
		}
		if target == nil {
			return fmt.Errorf("no task matching prefix %q", prefix)
		}
		remote, err := connect()
		if err != nil {
			return err
		}
		defer remote.Close()
		stdDir, samples, err := runRemoteAutoRename(ctx, remote, target, delivDir)
		if err != nil {
			return err
		}
		target.Status = taskDone
		target.OutputDir = delivDir
		target.StandardizedDir = stdDir
		if len(samples) > 0 {
			target.Samples = samples
		}
		target.Error = ""
		target.UpdatedAt = time.Now().UTC()
		if err := dlState.Save(cfg.Runtime.StateFile); err != nil {
			return err
		}
		log.Printf("FINALIZE-TASK completed task=%s standardized=%s samples=%d", target.ID[:12], stdDir, len(samples))
		return nil
	}
	if strings.TrimSpace(*sendNotify) != "" {
		if cfg.Analysis == nil || cfg.Notify == nil {
			return errors.New("-send-notify requires analysis and notify sections in config")
		}
		if !cfg.Runtime.DryRun {
			unlock, err := acquireLock(cfg.Runtime.StateFile + ".lock")
			if err != nil {
				return err
			}
			defer unlock()
		}
		dlState, err := LoadState(cfg.Runtime.StateFile)
		if err != nil {
			return err
		}
		aState, err := LoadAnalysisState(cfg.Analysis.StateFile)
		if err != nil {
			return err
		}
		var remote Remote
		if !cfg.Runtime.DryRun && cfg.Notify.AttachWebSummary {
			remote, err = connect()
			if err != nil {
				return err
			}
			defer remote.Close()
		}
		if cfg.Runtime.DryRun {
			batches := collectNotifiableBatches(dlState, aState, strings.TrimSpace(*sendNotify))
			log.Printf("DRY-RUN -send-notify matched %d completed batches", len(batches))
			return nil
		}
		sent, err := SendCompletionNotifications(ctx, remote, cfg, dlState, aState, strings.TrimSpace(*sendNotify))
		if sent > 0 {
			if sErr := dlState.Save(cfg.Runtime.StateFile); sErr != nil {
				return errors.Join(err, sErr)
			}
		}
		return err
	}
	if *analysisOnly {
		if cfg.Analysis == nil || !cfg.Analysis.Enabled {
			return errors.New("-analysis-only requires analysis.enabled: true in config")
		}
		dlState, err := LoadState(cfg.Runtime.StateFile)
		if err != nil {
			return err
		}
		var remote Remote
		if !cfg.Runtime.DryRun {
			remote, err = connect()
			if err != nil {
				return err
			}
			defer remote.Close()
		}
		_, err = RunAnalysisCycle(ctx, remote, cfg, dlState, AnalysisRunOptions{
			DryRun:        cfg.Runtime.DryRun,
			IgnoreWindow:  *ignoreWindow,
			RetryAnalysis: *retryAnalysis,
		})
		if !cfg.Runtime.DryRun && cfg.Notify != nil && cfg.Notify.Enabled {
			// Acquire tasks.json.lock non-blockingly only when checking/stamping NotifiedAt,
			// so an active multi-hour download never blocks 5-minute SGE job scheduling.
			if unlock, lockErr := acquireLock(cfg.Runtime.StateFile + ".lock"); lockErr == nil {
				defer unlock()
				if freshDL, dErr := LoadState(cfg.Runtime.StateFile); dErr == nil {
					if aState, aErr := LoadAnalysisState(cfg.Analysis.StateFile); aErr == nil {
						sent, nErr := SendCompletionNotifications(ctx, remote, cfg, freshDL, aState, "")
						if sent > 0 {
							if sErr := freshDL.Save(cfg.Runtime.StateFile); sErr != nil {
								err = errors.Join(err, sErr)
							}
						}
						if nErr != nil {
							err = errors.Join(err, nErr)
						}
					}
				}
			} else {
				log.Printf("PHASE-B completion notify deferred while download pipeline holds lock")
			}
		}
		return err
	}
	var accounts []mailAccount
	for _, settings := range cfg.accounts() {
		if cfg.Runtime.DryRun || *markBaseline {
			settings.MarkSeen = false
		}
		mb := NewMailbox(settings, os.Getenv(settings.PasswordEnv))
		defer mb.Close()
		accounts = append(accounts, mailAccount{settings, mb})
	}
	var onlyUIDs map[string]bool
	if strings.TrimSpace(*onlyUIDFlag) != "" {
		onlyUIDs = map[string]bool{}
		for _, part := range strings.Split(*onlyUIDFlag, ",") {
			if u := strings.TrimSpace(part); u != "" {
				onlyUIDs[u] = true
			}
		}
	}
	if *markBaseline {
		return runBaselineScan(ctx, cfg, accounts, onlyUIDs)
	}
	return runAccountsWithOptions(ctx, cfg, accounts, connect, *retryFailed, *ignoreWindow, *retryAnalysis, onlyUIDs)
}

type mailAccount struct {
	cfg    MailboxCfg
	source MailSource
}

func runAccounts(ctx context.Context, cfg *Config, accounts []mailAccount, connect func() (Remote, error), retryFailed bool) error {
	return runAccountsWithOptions(ctx, cfg, accounts, connect, retryFailed, false, false, nil)
}

func taskNeedsTransientMailCreds(cfg *Config, t *Task) bool {
	if t == nil || t.ManualIgnored || t.Status == taskDone || t.Creds != nil {
		return false
	}
	if t.Status == taskBlocked && (isDiskQuotaError(t.Error) || len(t.UnknownSamples) > 0) {
		return false
	}
	if t.Vendor == "haplox" {
		return true
	}
	if cfg != nil {
		if v := cfg.Vendors[t.Vendor]; v != nil && v.Server.UseMailCredentials {
			return true
		}
	}
	return false
}

func isDiskQuotaError(errText string) bool {
	lower := strings.ToLower(strings.TrimSpace(errText))
	if lower == "" {
		return false
	}
	return strings.Contains(lower, "rc=71") ||
		strings.Contains(lower, "insufficient free disk space") ||
		strings.Contains(lower, "usage quota exceeded") ||
		strings.Contains(lower, "disk free space or root usage quota exceeded")
}

func probeRemoteDiskGB(ctx context.Context, remote Remote, dir string, checkUsed bool) (availGB int, usedGB int, ok bool) {
	if remote == nil || strings.TrimSpace(dir) == "" {
		return 0, 0, false
	}
	q := shellQuote(dir)
	cmd := fmt.Sprintf("mkdir -p -- %s 2>/dev/null || true; df -BG --output=avail %s 2>/dev/null | tail -n 1 | tr -dc '0-9'", q, q)
	if checkUsed {
		cmd += fmt.Sprintf("; printf '\\n'; du -sBG %s 2>/dev/null | awk '{gsub(/[^0-9]/,\"\",$1); print $1}'", q)
	}
	res, err := remote.Run(ctx, cmd, 30)
	if err != nil || res == nil || res.RC != 0 {
		return 0, 0, false
	}
	lines := strings.Split(strings.TrimSpace(res.Stdout), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) == "" {
		return 0, 0, false
	}
	var a, u int
	if _, err := fmt.Sscanf(strings.TrimSpace(lines[0]), "%d", &a); err != nil {
		return 0, 0, false
	}
	if checkUsed && len(lines) >= 2 && strings.TrimSpace(lines[1]) != "" {
		_, _ = fmt.Sscanf(strings.TrimSpace(lines[1]), "%d", &u)
	}
	return a, u, true
}

// autoUnblockRecoveredDiskTasks polls free disk space for any non-ignored tasks currently paused
// on rc=71 disk guardrails, automatically returning them to pending once free space reaches
// MinFreeGB + needGB + hysteresis buffer (so transient mail creds are re-hydrated right before download).
func autoUnblockRecoveredDiskTasks(
	ctx context.Context,
	cfg *Config,
	state *State,
	remote Remote,
	connect func() (Remote, error),
	save func() error,
	nowUTC time.Time,
) (Remote, error) {
	var held []*Task
	stamped := false
	for _, t := range state.Tasks {
		if t == nil || t.ManualIgnored || (t.Status != taskBlocked && t.Status != taskFailed) {
			continue
		}
		if !isDiskQuotaError(t.Error) {
			continue
		}
		if t.Status != taskBlocked {
			t.Status = taskBlocked
			stamped = true
		}
		if t.DiskHeldSince == "" {
			ts := nowUTC
			if !t.UpdatedAt.IsZero() {
				ts = t.UpdatedAt.UTC()
			}
			t.DiskHeldSince = ts.Format(time.RFC3339)
			stamped = true
		}
		held = append(held, t)
	}
	if len(held) == 0 || cfg.Runtime.DryRun {
		if stamped && !cfg.Runtime.DryRun {
			_ = save()
		}
		return remote, nil
	}
	sort.Slice(held, func(i, j int) bool { return held[i].ID < held[j].ID })

	if remote == nil {
		var err error
		remote, err = connect()
		if err != nil {
			if stamped {
				_ = save()
			}
			return nil, err
		}
	}

	type diskStat struct {
		avail int
		used  int
		ok    bool
	}
	statsByRoot := map[string]diskStat{}
	availByRoot := map[string]int{}
	checkUsed := cfg.Runtime.MaxRootUsageGB > 0
	for _, t := range held {
		v := cfg.Vendors[t.Vendor]
		if v == nil {
			continue
		}
		root := v.Server.DownloadRoot
		if root == "" {
			root = v.Server.Workdir
		}
		if root == "" {
			continue
		}
		if _, seen := statsByRoot[root]; !seen {
			a, u, ok := probeRemoteDiskGB(ctx, remote, root, checkUsed)
			statsByRoot[root] = diskStat{avail: a, used: u, ok: ok}
			if ok {
				availByRoot[root] = a
			}
		}
	}

	alertHrs := 72
	if cfg.Notify != nil && cfg.Notify.DiskHoldAlertHrs > 0 {
		alertHrs = cfg.Notify.DiskHoldAlertHrs
	}
	var overdueToAlert []*Task
	changed := stamped

	for _, t := range held {
		v := cfg.Vendors[t.Vendor]
		if v == nil {
			continue
		}
		root := v.Server.DownloadRoot
		if root == "" {
			root = v.Server.Workdir
		}
		st, ok := statsByRoot[root]
		if !ok || !st.ok {
			continue
		}
		minAvail, maxUsed := diskAutoResumeThresholdForTask(cfg.Runtime, t)
		availOK := cfg.Runtime.MinFreeGB <= 0 || st.avail >= minAvail
		usedOK := !checkUsed || st.used <= maxUsed
		if availOK && usedOK {
			t.Status = taskPending
			t.Attempts = 0
			t.Error = ""
			t.DiskHeldSince = ""
			t.DiskAlertedAt = ""
			t.UpdatedAt = nowUTC
			changed = true
			log.Printf("DISK-GUARD auto-resumed task=%s vendor=%s avail=%dG >= resume_threshold=%dG",
				t.ID[:12], t.Vendor, st.avail, minAvail)
			continue
		}
		if t.DiskAlertedAt == "" && t.DiskHeldSince != "" {
			if since, pErr := time.Parse(time.RFC3339, t.DiskHeldSince); pErr == nil && nowUTC.Sub(since) >= time.Duration(alertHrs)*time.Hour {
				overdueToAlert = append(overdueToAlert, t)
			}
		}
	}

	if len(overdueToAlert) > 0 && cfg.Notify != nil && cfg.Notify.Enabled {
		if aErr := SendProlongedDiskHoldAlert(ctx, cfg, overdueToAlert, availByRoot); aErr != nil {
			log.Printf("DISK-GUARD prolonged hold alert email failed: %v", aErr)
		} else {
			ts := nowUTC.Format(time.RFC3339)
			for _, t := range overdueToAlert {
				t.DiskAlertedAt = ts
			}
			changed = true
			log.Printf("DISK-GUARD sent prolonged hold (>%dh) alert email for %d tasks", alertHrs, len(overdueToAlert))
		}
	}

	if changed {
		if sErr := save(); sErr != nil {
			return remote, sErr
		}
	}
	return remote, nil
}

func runAccountsWithOptions(ctx context.Context, cfg *Config, accounts []mailAccount, connect func() (Remote, error), retryFailed, ignoreWindow, retryAnalysis bool, onlyUIDs map[string]bool) error {
	if !cfg.Runtime.DryRun {
		unlock, err := acquireLock(cfg.Runtime.StateFile + ".lock")
		if err != nil {
			return err
		}
		defer unlock()
	}
	state, err := LoadState(cfg.Runtime.StateFile)
	if err != nil {
		return err
	}
	scope := executionScope(cfg)
	if state.Scope != "" && state.Scope != scope {
		return errors.New("execution configuration changed; use a separate state_file to avoid reusing completion records")
	}
	state.Scope = scope
	save := func() error {
		if cfg.Runtime.DryRun {
			return nil
		}
		return state.Save(cfg.Runtime.StateFile)
	}
	if retryFailed {
		for _, t := range state.Tasks {
			if !t.ManualIgnored && (t.Status == taskFailed || t.Status == taskBlocked) {
				t.Status = taskPending
				t.Attempts = 0
				t.Error = ""
			}
		}
		// Blocked messages are forgotten so the next scan extracts them again.
		for key, m := range state.Messages {
			if m.Error != "" {
				delete(state.Messages, key)
			}
		}
		if err = save(); err != nil {
			return err
		}
	}
	// Auto-unblock tasks that previously parked due to unpersisted in-memory mail credentials
	// (e.g., email arrived while SSH jump-host tunnel was offline) so this scan re-hydrates them via PEEK.
	recoveredCreds := false
	for _, t := range state.Tasks {
		if !t.ManualIgnored && isSelfGeneratedNotificationMail(cfg, &Mail{Subject: t.SourceSubject, SenderAddr: t.SourceSender}) {
			t.ManualIgnored = true
			t.Status = taskBlocked
			t.Error = "系统自身发送的生信交付完成回执通知，自动忽略"
			recoveredCreds = true
			continue
		}
		if !t.ManualIgnored && t.Status == taskBlocked {
			if strings.Contains(t.Error, "missing transient ") || strings.Contains(t.Error, "tosutil credentials not configured in .tosutilconfig") {
				t.Status = taskPending
				t.Attempts = 0
				t.Error = ""
				recoveredCreds = true
			} else if strings.Contains(t.Error, "invalid checksum manifest syntax:") && t.Attempts < cfg.Runtime.MaxAttempts {
				t.Status = taskPending
				t.Error = ""
				recoveredCreds = true
			}
		}
	}
	if recoveredCreds {
		if err = save(); err != nil {
			return err
		}
	}
	var remote Remote
	defer func() {
		if remote != nil {
			remote.Close()
		}
	}()
	var diskProbeErr error
	remote, diskProbeErr = autoUnblockRecoveredDiskTasks(ctx, cfg, state, remote, connect, save, time.Now().UTC())
	var errs []error
	if diskProbeErr != nil {
		errs = append(errs, fmt.Errorf("disk recovery probe: %w", diskProbeErr))
	}
	var ackAccounts []mailAccount
	for _, account := range accounts {
		if err := ctx.Err(); err != nil {
			return err
		}
		skip := func(uid string, valid uint32) bool {
			if len(onlyUIDs) > 0 && !onlyUIDs[uid] {
				return true
			}
			msg := state.Messages[messageKey(mailboxScope(account.cfg, valid), uid)]
			if msg == nil {
				return false
			}
			for _, tid := range msg.Tasks {
				if taskNeedsTransientMailCreds(cfg, state.Tasks[tid]) {
					return false
				}
			}
			return true
		}
		mails, fetchErr := account.source.Fetch(skip)
		if fetchErr != nil {
			errs = append(errs, fmt.Errorf("fetch %s/%s: %w", account.cfg.User, account.cfg.Folder, fetchErr))
		} else if account.cfg.MarkSeen {
			ackAccounts = append(ackAccounts, account)
		}
		for _, m := range mails {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := recordDelivery(cfg, account.cfg, state, m); err != nil {
				// Persist the failure so a bad mail is not re-fetched every run and cannot
				// crowd newer mail out of max_messages; -retry-failed clears it.
				scope := mailboxScope(account.cfg, m.UIDValidity)
				state.Messages[messageKey(scope, m.UID)] = &MessageState{
					Scope:        scope,
					UID:          m.UID,
					Mailbox:      account.cfg.User,
					Subject:      strings.TrimSpace(m.Subject),
					Sender:       formatMailSenderDisplay(m),
					Date:         strings.TrimSpace(m.Date),
					Decision:     "blocked",
					FilterReason: fmt.Sprintf("邮件地址或发件域校验拦截：%v", err),
					RecordedAt:   time.Now().UTC(),
					Error:        fmt.Sprintf("%s/%s UID %s: %v", account.cfg.User, account.cfg.Folder, m.UID, err),
				}
			}
			if err := save(); err != nil {
				return err
			}
		}
	}
	var blocked []string
	for _, m := range state.Messages {
		if m.Error != "" {
			blocked = append(blocked, m.Error)
		}
	}
	sort.Strings(blocked)
	for _, detail := range blocked {
		errs = append(errs, fmt.Errorf("mail blocked, requires -retry-failed after resolving: %s", detail))
	}
	ids := make([]string, 0, len(state.Tasks))
	for id := range state.Tasks {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if cfg.Runtime.DryRun {
		for _, id := range ids {
			t := state.Tasks[id]
			if t.Status != taskDone {
				sampleSummary := formatDryRunSamples(t.Samples, t.DeclaredCount)
				log.Printf("DRY-RUN task=%s vendor=%s source=%s est_gb=%.2f supplement=%v samples=%s attempts=%d/%d; download and checksum plan only",
					id[:12], t.Vendor, t.Address, t.EstimatedGB, t.IsSupplement, sampleSummary, t.Attempts, cfg.Runtime.MaxAttempts)
			}
		}
		if cfg.Analysis != nil && cfg.Analysis.Enabled {
			if _, aErr := RunAnalysisCycle(ctx, nil, cfg, state, AnalysisRunOptions{
				DryRun:        true,
				IgnoreWindow:  ignoreWindow,
				RetryAnalysis: retryAnalysis,
			}); aErr != nil {
				errs = append(errs, aErr)
			}
		}
		return errors.Join(errs...)
	}
	for _, id := range ids {
		t := state.Tasks[id]
		if t.Status == taskDone || t.ManualIgnored {
			continue
		}
		if t.Status == taskBlocked || t.Attempts >= cfg.Runtime.MaxAttempts {
			if isDiskQuotaError(t.Error) {
				minAvail, _ := diskAutoResumeThresholdForTask(cfg.Runtime, t)
				log.Printf("DISK-GUARD holding task=%s vendor=%s until /share free >= %dG", id[:12], t.Vendor, minAvail)
				continue
			}
			errs = append(errs, fmt.Errorf("task %s requires -retry-failed after resolving: %s", id, t.Error))
			continue
		}
		if remote == nil {
			remote, err = connect()
			if err != nil {
				return errors.Join(append(errs, err)...)
			}
		}
		for t.Attempts < cfg.Runtime.MaxAttempts {
			if err = ctx.Err(); err != nil {
				return err
			}
			t.Status = taskRunning
			t.Attempts++
			t.UpdatedAt = time.Now().UTC()
			if err = save(); err != nil {
				return err
			}
			result := executeTask(ctx, remote, cfg, t)
			log.Printf("%s", result.Detail)
			t.UpdatedAt = time.Now().UTC()
			t.Error = result.Detail
			switch {
			case result.OK:
				t.Status = taskDone
				t.OutputDir = result.OutputDir
				if result.StandardizedDir != "" {
					t.StandardizedDir = result.StandardizedDir
				}
				if len(result.Samples) > 0 {
					t.Samples = result.Samples
				}
				t.Error = ""
				t.DiskHeldSince = ""
				t.DiskAlertedAt = ""
			case result.Busy:
				t.Status = taskPending
				t.Attempts--
			case result.DiskHold:
				t.Status = taskBlocked
				if t.Attempts > 0 {
					t.Attempts--
				}
				if t.DiskHeldSince == "" {
					t.DiskHeldSince = t.UpdatedAt.Format(time.RFC3339)
				}
			case result.Uncertain:
				t.Status = taskFailed
			case result.Retryable:
				t.Status = taskFailed
			default:
				t.Status = taskBlocked
			}
			if err = save(); err != nil {
				return err
			}
			if result.Uncertain {
				return errors.Join(append(errs, fmt.Errorf("task %s: %w", id, ErrRemoteUncertain))...)
			}
			if result.OK {
				break
			}
			if result.DiskHold {
				minAvail, _ := diskAutoResumeThresholdForTask(cfg.Runtime, t)
				log.Printf("DISK-GUARD paused task=%s vendor=%s; will auto-resume once /share free >= %dG", id[:12], t.Vendor, minAvail)
				break
			}
			if result.Busy {
				return errors.Join(append(errs, fmt.Errorf("task %s remote output directory busy", id))...)
			}
			if !result.Retryable || t.Attempts >= cfg.Runtime.MaxAttempts {
				errs = append(errs, fmt.Errorf("task %s failed: %s", id, t.Error))
				break
			}
			if err = waitContext(ctx, time.Duration(cfg.Runtime.RetryDelaySec)*time.Second); err != nil {
				return err
			}
		}
	}
	for _, account := range ackAccounts {
		currentScope := mailboxScope(account.cfg, account.source.Validity())
		for _, m := range state.Messages {
			if m.Scope == currentScope && !m.Acknowledged && state.messageDone(m) {
				if err = account.source.MarkSeen(m.UID); err != nil {
					errs = append(errs, fmt.Errorf("acknowledge %s/%s UID %s: %w", account.cfg.User, account.cfg.Folder, m.UID, err))
					continue
				}
				m.Acknowledged = true
				if err = save(); err != nil {
					return err
				}
			}
		}
	}
	if cfg.Analysis != nil && cfg.Analysis.Enabled {
		if remote == nil {
			remote, err = connect()
			if err != nil {
				errs = append(errs, fmt.Errorf("analysis connect: %w", err))
			}
		}
		if remote != nil {
			if _, aErr := RunAnalysisCycle(ctx, remote, cfg, state, AnalysisRunOptions{
				DryRun:        cfg.Runtime.DryRun,
				IgnoreWindow:  ignoreWindow,
				RetryAnalysis: retryAnalysis,
			}); aErr != nil {
				errs = append(errs, aErr)
			}
			if !cfg.Runtime.DryRun && cfg.Notify != nil && cfg.Notify.Enabled {
				if aState, lErr := LoadAnalysisState(cfg.Analysis.StateFile); lErr == nil {
					sent, nErr := SendCompletionNotifications(ctx, remote, cfg, state, aState, "")
					if sent > 0 {
						if sErr := save(); sErr != nil {
							errs = append(errs, sErr)
						}
					}
					if nErr != nil {
						errs = append(errs, nErr)
					}
				}
			}
		}
	}
	return errors.Join(errs...)
}

func waitContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// isSelfGeneratedNotificationMail detects outbound completion/alert emails sent by yunzhun-oss itself
// (which quote OSS/OBS delivery URIs in their summary table and arrive in recipients' monitored inboxes),
// preventing self-echo redelivery loops.
func isSelfGeneratedNotificationMail(cfg *Config, m *Mail) bool {
	if m == nil {
		return false
	}
	subj := strings.TrimSpace(m.Subject)
	if strings.Contains(subj, "【生信自动交付完成】") ||
		strings.Contains(subj, "[生信自动交付完成]") ||
		strings.Contains(subj, "【生信磁盘空间不足超期提醒】") ||
		strings.Contains(subj, "单细胞标准生信自动交付") {
		return true
	}
	if cfg != nil && cfg.Notify != nil {
		if from := strings.TrimSpace(cfg.Notify.From); from != "" && strings.EqualFold(strings.TrimSpace(m.SenderAddr), from) {
			return true
		}
		if pfx := strings.TrimSpace(cfg.Notify.SubjectPrefix); pfx != "" && strings.Contains(subj, pfx) {
			return true
		}
	}
	return false
}

// recordDelivery commits nothing on error: tasks and the message record are added together.
func recordDelivery(cfg *Config, mailbox MailboxCfg, state *State, m *Mail) error {
	var groups []Classified
	var err error
	if !isSelfGeneratedNotificationMail(cfg, m) {
		groups, err = ClassifyAll(m, cfg.Vendors)
		if err != nil {
			return err
		}
	}
	meta := ParseMailMetadata(m)
	mailScope := mailboxScope(mailbox, m.UIDValidity)
	mailKey := messageKey(mailScope, m.UID)
	senderDisp := formatMailSenderDisplay(m)
	nowUTC := time.Now().UTC()
	record := &MessageState{
		Scope:      mailScope,
		UID:        m.UID,
		Mailbox:    mailbox.User,
		Subject:    strings.TrimSpace(m.Subject),
		Sender:     senderDisp,
		Date:       strings.TrimSpace(m.Date),
		RecordedAt: nowUTC,
		Ignored:    len(groups) == 0,
	}
	if len(groups) == 0 {
		record.Decision = "filtered"
		record.FilterReason = explainMailFilterReason(m)
	} else {
		record.Decision = "accepted"
	}
	var newTasks []*Task
	var updatedExisting []*Task
	evidence := sourceAddresses(m)
	mailTime, _ := time.Parse(time.RFC3339, m.Date)
	holdUnknown := cfg.Runtime.HoldUnknownMailSamples && len(meta.UnknownSamples) > 0
	var vendorLabels []string
	for _, group := range groups {
		vendor := cfg.Vendors[group.Vendor]
		if vendor == nil || !vendor.Enabled || !senderAllowedForMail(vendor, m.SenderDomain, meta.OrigSenderDomain) {
			return errors.New("classifier selected disabled or sender-restricted vendor")
		}
		vendorLabels = append(vendorLabels, group.Vendor)
		for _, candidate := range group.Addresses {
			address, err := normalizeAddress(group.Vendor, candidate)
			if err != nil {
				return err
			}
			if !evidence[address] {
				return errors.New("classifier returned an ungrounded address")
			}
			baseID := digest(state.Scope, group.Vendor, address)
			id := baseID
			batchKey := ""
			existing := state.Tasks[baseID]
			if existing != nil && cfg.Runtime.AllowRedeliveryOnNewMail && existing.Status == taskDone && !mailTime.IsZero() && mailTime.After(existing.UpdatedAt) && shouldCreateRedeliveryBatch(existing, meta) {
				// Q2.4: Same OSS/OBS path received a genuinely new/supplemental delivery notification after prior completion.
				batchKey = mailTime.UTC().Format("20060102T150405Z") + "-" + digest(m.Subject, m.Date)[:8]
				id = digest(state.Scope, group.Vendor, address, batchKey)
				existing = state.Tasks[id]
			}
			var credsPtr *RuntimeCreds
			if c, ok := meta.Creds[address]; ok {
				copyC := c
				credsPtr = &copyC
			}
			if existing == nil {
				initialStatus := taskPending
				initialErr := ""
				if holdUnknown {
					initialStatus = taskBlocked
					initialErr = fmt.Sprintf("检测到未识别的样本编号 [%s]（不在已确认编码规则内），已暂停自动下载，待云准人员确认",
						strings.Join(meta.UnknownSamples, ", "))
				}
				newTasks = append(newTasks, &Task{
					ID:             id,
					Vendor:         group.Vendor,
					Address:        address,
					BatchKey:       batchKey,
					EstimatedGB:    meta.EstimatedGB,
					DeclaredCount:  meta.DeclaredCount,
					IsSupplement:   meta.IsSupplement || batchKey != "",
					Samples:        meta.Samples,
					UnknownSamples: append([]string(nil), meta.UnknownSamples...),
					SourceMailKey:  mailKey,
					SourceMailbox:  mailbox.User,
					SourceUID:      m.UID,
					SourceSubject:  strings.TrimSpace(m.Subject),
					SourceSender:   senderDisp,
					SourceDate:     strings.TrimSpace(m.Date),
					Status:         initialStatus,
					Error:          initialErr,
					UpdatedAt:      nowUTC,
					Creds:          credsPtr,
				})
			} else {
				// Hydrate transient credentials / richer metadata on pending/failed tasks without mutating completed tasks.
				if credsPtr != nil && existing.Status != taskDone {
					existing.Creds = credsPtr
				}
				if existing.EstimatedGB == 0 && meta.EstimatedGB > 0 {
					existing.EstimatedGB = meta.EstimatedGB
					updatedExisting = append(updatedExisting, existing)
				}
				if len(existing.Samples) == 0 && len(meta.Samples) > 0 {
					existing.Samples = meta.Samples
					updatedExisting = append(updatedExisting, existing)
				}
				if existing.SourceSubject == "" && strings.TrimSpace(m.Subject) != "" {
					existing.SourceMailKey = mailKey
					existing.SourceMailbox = mailbox.User
					existing.SourceUID = m.UID
					existing.SourceSubject = strings.TrimSpace(m.Subject)
					existing.SourceSender = senderDisp
					existing.SourceDate = strings.TrimSpace(m.Date)
				}
			}
			record.Tasks = append(record.Tasks, id)
		}
	}
	if len(groups) > 0 {
		if holdUnknown {
			record.Decision = "attention"
			record.FilterReason = fmt.Sprintf("待人工确认：检测到未识别的样本编号 [%s]，已暂停自动下载", strings.Join(meta.UnknownSamples, ", "))
		} else if len(meta.Samples) > 0 {
			var sNames []string
			for _, sc := range meta.Samples {
				sNames = append(sNames, sc.RawID)
			}
			record.FilterReason = fmt.Sprintf("已接管 %s 数据交付（识别 %d 个标准样本：%s）",
				strings.Join(vendorLabels, "/"), len(sNames), summarizeIDs(sNames, 5))
		} else {
			record.FilterReason = fmt.Sprintf("已接管 %s 数据交付，下载后自动从目录识别样本号", strings.Join(vendorLabels, "/"))
		}
	}
	_ = updatedExisting
	for _, task := range newTasks {
		state.Tasks[task.ID] = task
	}
	state.Messages[mailKey] = record
	return nil
}

// shouldCreateRedeliveryBatch distinguishes genuine supplemental deliveries reusing a shared URI
// from human PM follow-up / QC-report emails (e.g. Novogene PM sending a report 3h later with the exact same J063 OSS path).
func shouldCreateRedeliveryBatch(existing *Task, meta MailMetadata) bool {
	if existing == nil {
		return false
	}
	if meta.IsSupplement {
		return true
	}
	if len(existing.Samples) == 0 {
		return true
	}
	if len(meta.Samples) == 0 {
		return false
	}
	have := make(map[string]bool, len(existing.Samples))
	for _, sc := range existing.Samples {
		if id := strings.ToUpper(strings.TrimSpace(sc.RawID)); id != "" {
			have[id] = true
		}
	}
	for _, sc := range meta.Samples {
		id := strings.ToUpper(strings.TrimSpace(sc.RawID))
		if id != "" && !have[id] {
			return true
		}
	}
	return false
}

// runBaselineScan scans mailboxes without creating download tasks, recording current historical
// messages into state.Messages with clear 'filtered' or 'baseline' audit decisions so future
// automated polling only processes newly arrived deliveries while exposing full inbox audit history.
func runBaselineScan(ctx context.Context, cfg *Config, accounts []mailAccount, onlyUIDs map[string]bool) error {
	if !cfg.Runtime.DryRun {
		unlock, err := acquireLock(cfg.Runtime.StateFile + ".lock")
		if err != nil {
			return err
		}
		defer unlock()
	}
	state, err := LoadState(cfg.Runtime.StateFile)
	if err != nil {
		return err
	}
	scope := executionScope(cfg)
	if state.Scope != "" && state.Scope != scope {
		return errors.New("execution configuration changed; use a separate state_file to avoid reusing completion records")
	}
	state.Scope = scope

	var errs []error
	filteredCnt, baselineCnt := 0, 0
	for _, account := range accounts {
		if err := ctx.Err(); err != nil {
			return err
		}
		skip := func(uid string, valid uint32) bool {
			if len(onlyUIDs) > 0 && !onlyUIDs[uid] {
				return true
			}
			return state.Messages[messageKey(mailboxScope(account.cfg, valid), uid)] != nil
		}
		mails, fetchErr := account.source.Fetch(skip)
		if fetchErr != nil {
			errs = append(errs, fmt.Errorf("baseline fetch %s/%s: %w", account.cfg.User, account.cfg.Folder, fetchErr))
		}
		for _, m := range mails {
			mailScope := mailboxScope(account.cfg, m.UIDValidity)
			mailKey := messageKey(mailScope, m.UID)
			var groups []Classified
			var cErr error
			if !isSelfGeneratedNotificationMail(cfg, m) {
				groups, cErr = ClassifyAll(m, cfg.Vendors)
			}
			meta := ParseMailMetadata(m)
			rec := &MessageState{
				Scope:      mailScope,
				UID:        m.UID,
				Mailbox:    account.cfg.User,
				Subject:    strings.TrimSpace(m.Subject),
				Sender:     formatMailSenderDisplay(m),
				Date:       strings.TrimSpace(m.Date),
				RecordedAt: time.Now().UTC(),
				Ignored:    true,
			}
			switch {
			case cErr != nil:
				rec.Decision = "baseline"
				rec.FilterReason = fmt.Sprintf("历史基线跳过：上线前历史邮件（%v）", cErr)
				baselineCnt++
			case len(groups) == 0:
				rec.Decision = "filtered"
				rec.FilterReason = explainMailFilterReason(m)
				filteredCnt++
			default:
				rec.Decision = "baseline"
				var vendors []string
				for _, g := range groups {
					vendors = append(vendors, g.Vendor)
				}
				vStr := strings.Join(vendors, "/")
				if len(meta.UnknownSamples) > 0 {
					rec.FilterReason = fmt.Sprintf("历史基线跳过：正式上线前存量交付邮件（%s，含未识别编号 %s，已忽略不触发下载）",
						vStr, summarizeIDs(meta.UnknownSamples, 6))
				} else if len(meta.Samples) > 0 {
					var sNames []string
					for _, sc := range meta.Samples {
						sNames = append(sNames, sc.RawID)
					}
					rec.FilterReason = fmt.Sprintf("历史基线跳过：正式上线前存量交付邮件（%s，样本 %s，不重复触发历史下载）",
						vStr, summarizeIDs(sNames, 6))
				} else {
					rec.FilterReason = fmt.Sprintf("历史基线跳过：正式上线前存量交付邮件（%s，不重复触发历史下载）", vStr)
				}
				baselineCnt++
			}
			if cfg.Runtime.DryRun {
				log.Printf("DRY-RUN BASELINE uid=%s decision=%s subject=%q reason=%s", rec.UID, rec.Decision, rec.Subject, rec.FilterReason)
				continue
			}
			state.Messages[mailKey] = rec
		}
	}
	if !cfg.Runtime.DryRun {
		if err := state.Save(cfg.Runtime.StateFile); err != nil {
			return errors.Join(append(errs, err)...)
		}
	}
	log.Printf("BASELINE scan complete: newly recorded=%d (filtered=%d, historical_deliveries_skipped=%d), active_tasks=%d",
		filteredCnt+baselineCnt, filteredCnt, baselineCnt, len(state.Tasks))
	return errors.Join(errs...)
}

func formatMailSenderDisplay(m *Mail) string {
	if m == nil {
		return ""
	}
	name := strings.TrimSpace(m.Sender)
	addr := strings.TrimSpace(m.SenderAddr)
	switch {
	case name != "" && addr != "" && !strings.Contains(name, addr):
		return fmt.Sprintf("%s <%s>", name, addr)
	case name != "":
		return name
	default:
		return addr
	}
}

func summarizeIDs(ids []string, limit int) string {
	if len(ids) == 0 {
		return ""
	}
	if limit <= 0 || len(ids) <= limit {
		return strings.Join(ids, ", ")
	}
	return fmt.Sprintf("%s 等共 %d 个", strings.Join(ids[:limit], ", "), len(ids))
}

func explainMailFilterReason(m *Mail) string {
	if m == nil {
		return "非数据交付邮件：邮件内容为空"
	}
	subj := strings.ToLower(strings.TrimSpace(m.Subject))
	body := strings.ToLower(m.BodyText)
	switch {
	case strings.Contains(subj, "库检报告") || strings.Contains(subj, "定量定性") || strings.Contains(body, "库检报告"):
		return "非数据交付邮件：文库定量/定性库检报告（无测序 FASTQ 交付链接）"
	case strings.Contains(subj, "确认启动") || strings.Contains(subj, "启动通知") || strings.Contains(subj, "项目启动"):
		return "非数据交付邮件：测序项目确认启动通知（数据尚未下机交付）"
	case strings.Contains(subj, "样本检测") || strings.Contains(subj, "样品检测") || strings.Contains(subj, "收样"):
		return "非数据交付邮件：收样或样本质检沟通邮件（无测序 FASTQ 交付链接）"
	case strings.Contains(subj, "生信自动交付完成") || strings.Contains(subj, "单细胞标准生信自动交付"):
		return "系统自身发送的生信交付完成回执通知，自动忽略"
	case strings.Contains(subj, "登录") || strings.Contains(subj, "安全提醒") || strings.Contains(subj, "验证码") || strings.Contains(subj, "授权码"):
		return "系统安全/邮箱客户端登录提醒邮件"
	case strings.Contains(subj, "发票") || strings.Contains(subj, "账单") || strings.Contains(subj, "对账") || strings.Contains(subj, "合同审批"):
		return "商务/财务/合同审批邮件（无测序 FASTQ 交付链接）"
	default:
		return "非数据交付邮件：正文未检测到云准合作厂商的 OSS / OBS / Rayfile 数据交付地址"
	}
}

func formatDryRunSamples(samples []SampleCodeInfo, declared int) string {
	if len(samples) == 0 {
		if declared > 0 {
			return fmt.Sprintf("declared=%d(names_in_dir)", declared)
		}
		return "none"
	}
	parts := make([]string, 0, len(samples))
	for _, s := range samples {
		parts = append(parts, fmt.Sprintf("%s(oa=%s,%s)", s.RawID, s.OANormalizedID, s.KitCategory))
	}
	if declared > len(samples) {
		return fmt.Sprintf("%d/%d:[%s,...]", len(samples), declared, strings.Join(parts, ","))
	}
	return fmt.Sprintf("%d:[%s]", len(samples), strings.Join(parts, ","))
}
