package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

type MailboxCfg struct {
	Host            string `yaml:"host"`
	Port            int    `yaml:"port"`
	SSL             bool   `yaml:"ssl"`
	User            string `yaml:"user"`
	PasswordEnv     string `yaml:"password_env"`
	Folder          string `yaml:"folder"`
	MarkSeen        bool   `yaml:"mark_seen"`
	SinceDays       int    `yaml:"since_days"`
	SeenFilter      string `yaml:"seen_filter"`
	TimeoutSec      int    `yaml:"timeout"`
	MaxMessages     int    `yaml:"max_messages"`
	MaxMessageBytes int64  `yaml:"max_message_bytes"`
}

// The callback preserves the decoder's strict field checks while applying defaults
// independently to each account. Explicit false and zero values are preserved.
func (m *MailboxCfg) UnmarshalYAML(decode func(any) error) error {
	type plain MailboxCfg
	v := plain{Port: 993, SSL: true, Folder: "INBOX", SinceDays: 14, SeenFilter: "ALL", TimeoutSec: 60, MaxMessages: 200, MaxMessageBytes: 64 << 20}
	if err := decode(&v); err != nil {
		return err
	}
	*m = MailboxCfg(v)
	return nil
}

type SSHCfg struct {
	Host        string `yaml:"host"`
	Port        int    `yaml:"port"`
	User        string `yaml:"user"`
	KeyFile     string `yaml:"key_file"`
	PasswordEnv string `yaml:"password_env"`
	KnownHosts  string `yaml:"known_hosts"`
	TimeoutSec  int    `yaml:"timeout"`
}
type VendorServerCfg struct {
	Ossutil               string   `yaml:"ossutil,omitempty" json:"Ossutil,omitempty"` // Omit when hashing legacy execution scopes.
	OssutilConfig         string   `yaml:"ossutil_config,omitempty" json:"OssutilConfig,omitempty"`
	Workdir               string   `yaml:"workdir"`
	TemplateConfig        string   `yaml:"template_config"`
	RunScript             string   `yaml:"run_script"`
	DownloadRoot          string   `yaml:"download_root"`
	MD5File               string   `yaml:"md5_file"`
	MD5CheckScript        string   `yaml:"md5_check_script"`
	OssDirKey             string   `yaml:"oss_dir_key"`
	Obsutil               string   `yaml:"obsutil"`
	ObsEndpoint           string   `yaml:"obs_endpoint,omitempty" json:"ObsEndpoint,omitempty"`
	Tosutil               string   `yaml:"tosutil,omitempty" json:"Tosutil,omitempty"`
	TosutilConfig         string   `yaml:"tosutil_config,omitempty" json:"TosutilConfig,omitempty"`
	Rayfile               string   `yaml:"rayfile,omitempty" json:"Rayfile,omitempty"`
	AllowedHosts          []string `yaml:"allowed_hosts,omitempty" json:"AllowedHosts,omitempty"`
	UseMailCredentials    bool     `yaml:"use_mail_credentials,omitempty" json:"UseMailCredentials,omitempty"`
	AutoRename            bool     `yaml:"auto_rename,omitempty" json:"AutoRename,omitempty"`
	CleanupFailedIncoming bool     `yaml:"cleanup_failed_incoming,omitempty" json:"CleanupFailedIncoming,omitempty"`
	VerifySubdir          string   `yaml:"verify_subdir"`
}
type VendorCfg struct {
	Enabled             bool            `yaml:"enabled"`
	SenderDomains       []string        `yaml:"sender_domains"`
	AllowForwardDomains []string        `yaml:"allow_forward_domains,omitempty"`
	BucketAllowlist     []string        `yaml:"bucket_allowlist,omitempty"`
	AddressPatterns     []string        `yaml:"address_patterns"`
	Server              VendorServerCfg `yaml:"server"`
}
type RuntimeCfg struct {
	DryRun                   bool    `yaml:"dry_run"`
	StateFile                string  `yaml:"state_file"`
	LogFile                  string  `yaml:"log_file"`
	EnvFile                  string  `yaml:"env_file"`
	MaxAttempts              int     `yaml:"max_attempts"`
	RetryDelaySec            int     `yaml:"retry_delay"`
	CommandTimeoutSec        int     `yaml:"command_timeout"`
	MinFreeGB                int     `yaml:"min_free_gb,omitempty"`
	MaxRootUsageGB           int     `yaml:"max_root_usage_gb,omitempty"`
	SizeSafetyFactor         float64 `yaml:"size_safety_factor,omitempty"`
	AllowRedeliveryOnNewMail bool    `yaml:"allow_redelivery_on_new_mail,omitempty"`
	HoldUnknownMailSamples   bool    `yaml:"hold_unknown_mail_samples,omitempty"`
}
type Config struct {
	Mailbox   MailboxCfg            `yaml:"mailbox,omitempty"`
	Mailboxes []MailboxCfg          `yaml:"mailboxes,omitempty"`
	SSH       SSHCfg                `yaml:"ssh"`
	Vendors   map[string]*VendorCfg `yaml:"vendors"`
	Runtime   RuntimeCfg            `yaml:"runtime"`
	Analysis  *AnalysisCfg          `yaml:"analysis,omitempty"`
	Notify    *NotifyCfg            `yaml:"notify,omitempty"`
	LLM       any                   `yaml:"llm"` // removed feature; present only to reject stale configs clearly
}

func loadConfig(filename string) (*Config, error) {
	b, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}
	c := Config{
		SSH:     SSHCfg{Port: 22, TimeoutSec: 30, KnownHosts: "~/.ssh/known_hosts"},
		Runtime: RuntimeCfg{DryRun: true, StateFile: ".state/tasks.json", EnvFile: ".env", MaxAttempts: 3, RetryDelaySec: 2, CommandTimeoutSec: 24 * 3600},
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err = dec.Decode(&c); err != nil {
		return nil, err
	}
	var extra any
	if err = dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("configuration must contain exactly one YAML document")
	}
	base, err := filepath.Abs(filepath.Dir(filename))
	if err != nil {
		return nil, err
	}
	paths := []*string{&c.Runtime.StateFile, &c.Runtime.LogFile, &c.Runtime.EnvFile, &c.SSH.KeyFile, &c.SSH.KnownHosts}
	if c.Analysis != nil {
		paths = append(paths, &c.Analysis.StateFile, &c.Analysis.SummaryFile, &c.Analysis.MetadataFile, &c.Analysis.ShimoTableFile)
	}
	for _, p := range paths {
		if *p != "" {
			*p = expandHome(*p)
			if !filepath.IsAbs(*p) {
				*p = filepath.Join(base, *p)
			}
		}
	}
	if err = c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}
func (c *Config) accounts() []MailboxCfg {
	if c.Mailboxes != nil {
		return c.Mailboxes
	}
	return []MailboxCfg{c.Mailbox}
}

func (c *Config) Validate() error {
	if c.Mailboxes != nil && c.Mailbox != (MailboxCfg{}) {
		return errors.New("configure either mailbox or mailboxes")
	}
	accounts := c.accounts()
	if len(accounts) == 0 {
		return errors.New("at least one mailbox is required")
	}
	seen := make(map[string]bool)
	for i, m := range accounts {
		if strings.TrimSpace(m.Host) == "" || strings.TrimSpace(m.User) == "" || strings.TrimSpace(m.PasswordEnv) == "" || strings.TrimSpace(m.Folder) == "" {
			return fmt.Errorf("mailbox %d requires host, user, password_env and folder", i+1)
		}
		if m.Port < 1 || m.Port > 65535 || m.TimeoutSec <= 0 || m.SinceDays < 0 || m.MaxMessages < 1 || m.MaxMessageBytes < 1 {
			return fmt.Errorf("invalid limits for mailbox %d", i+1)
		}
		if m.SeenFilter != "ALL" && m.SeenFilter != "UNSEEN" {
			return fmt.Errorf("mailbox %d seen_filter must be ALL or UNSEEN", i+1)
		}
		key := mailboxScope(m, 0)
		if seen[key] {
			return fmt.Errorf("duplicate mailbox %d (%s/%s)", i+1, m.User, m.Folder)
		}
		seen[key] = true
	}
	required := map[string]string{"ssh.host": c.SSH.Host, "ssh.user": c.SSH.User, "ssh.known_hosts": c.SSH.KnownHosts, "runtime.state_file": c.Runtime.StateFile}
	for name, v := range required {
		if strings.TrimSpace(v) == "" {
			return fmt.Errorf("%s is required", name)
		}
	}
	if c.SSH.Port < 1 || c.SSH.Port > 65535 || c.SSH.TimeoutSec <= 0 {
		return errors.New("invalid SSH port or timeout")
	}
	if c.Runtime.MaxAttempts < 1 || c.Runtime.MaxAttempts > 20 || c.Runtime.RetryDelaySec < 0 || c.Runtime.CommandTimeoutSec < 1 {
		return errors.New("invalid runtime retry/timeout settings")
	}
	if c.Runtime.MinFreeGB < 0 || c.Runtime.MaxRootUsageGB < 0 || c.Runtime.SizeSafetyFactor < 0 {
		return errors.New("invalid disk guard settings")
	}
	enabled := 0
	for name, v := range c.Vendors {
		if v == nil {
			return fmt.Errorf("nil vendor %s", name)
		}
		if !v.Enabled {
			continue
		}
		enabled++
		if name != "novogene" && name != "xingyuan" && name != "haplox" && name != "jiema" && name != "skyseq" {
			return fmt.Errorf("unknown vendor %s", name)
		}
		for _, domain := range append(append([]string(nil), v.SenderDomains...), v.AllowForwardDomains...) {
			if domain == "" || strings.ContainsAny(domain, "@ /\\\r\n\t") || strings.HasPrefix(domain, ".") {
				return fmt.Errorf("invalid sender domain for %s", name)
			}
		}
		for _, bkt := range v.BucketAllowlist {
			if !bucketPattern.MatchString(strings.ToLower(bkt)) {
				return fmt.Errorf("invalid bucket_allowlist entry %q for %s", bkt, name)
			}
		}
		for _, p := range v.AddressPatterns {
			if _, err := regexp.Compile(p); err != nil {
				return fmt.Errorf("%s pattern: %w", name, err)
			}
		}
		s := &v.Server
		isOSSVendor := name == "novogene" || name == "jiema"
		if s.Ossutil != "" && (!isOSSVendor || s.TemplateConfig != "" || s.RunScript != "") {
			return errors.New("ossutil requires novogene/jiema and cannot be combined with template_config/run_script")
		}
		if s.Ossutil == "" && name != "haplox" && name != "skyseq" && !path.IsAbs(s.Workdir) {
			return fmt.Errorf("%s workdir must be absolute", name)
		}
		if s.VerifySubdir == "" {
			s.VerifySubdir = "."
		}
		if !safeRelative(s.VerifySubdir) {
			return fmt.Errorf("%s invalid verify_subdir", name)
		}
		if s.OssDirKey == "" {
			s.OssDirKey = "oss-dir"
		}
		if !regexp.MustCompile(`^[A-Za-z0-9_-]+$`).MatchString(s.OssDirKey) {
			return errors.New("invalid oss_dir_key")
		}
		switch name {
		case "novogene", "jiema":
			if !path.IsAbs(s.DownloadRoot) {
				return fmt.Errorf("%s requires an absolute download_root", name)
			}
			if s.Ossutil == "" && (!safeRelative(s.TemplateConfig) || !safeRelative(s.RunScript)) {
				return fmt.Errorf("%s requires ossutil or relative template_config/run_script", name)
			}
			if s.MD5File == "" {
				s.MD5File = "MD5.txt"
			}
		case "xingyuan":
			if s.Obsutil == "" {
				s.Obsutil = "obsutil"
			}
			if s.ObsEndpoint != "" && !safeHostRe.MatchString(s.ObsEndpoint) {
				return fmt.Errorf("xingyuan invalid obs_endpoint %q", s.ObsEndpoint)
			}
		case "haplox":
			root := s.DownloadRoot
			if root == "" {
				root = s.Workdir
			}
			if !path.IsAbs(root) {
				return errors.New("haplox requires an absolute download_root or workdir")
			}
			if s.Rayfile == "" {
				s.Rayfile = "rayfile-c"
			}
			if len(s.AllowedHosts) == 0 {
				s.AllowedHosts = []string{"ksefile.hpccube.com"}
			}
			for _, h := range s.AllowedHosts {
				if !safeHostRe.MatchString(h) {
					return fmt.Errorf("haplox invalid allowed_hosts entry %q", h)
				}
			}
		case "skyseq":
			root := s.DownloadRoot
			if root == "" {
				root = s.Workdir
			}
			if !path.IsAbs(root) {
				return errors.New("skyseq requires an absolute download_root or workdir")
			}
			if s.Tosutil == "" {
				s.Tosutil = "tosutil"
			}
		}
		if s.MD5File != "" && !safeRelative(s.MD5File) {
			return fmt.Errorf("%s invalid md5_file", name)
		}
		if strings.ContainsAny(s.MD5CheckScript+s.Obsutil+s.Ossutil+s.OssutilConfig+s.Tosutil+s.TosutilConfig+s.Rayfile, "\r\n\x00") ||
			(s.MD5CheckScript != "" && !path.IsAbs(s.MD5CheckScript) && !strings.HasPrefix(s.MD5CheckScript, "~/")) ||
			(s.OssutilConfig != "" && !path.IsAbs(s.OssutilConfig) && !strings.HasPrefix(s.OssutilConfig, "~/")) ||
			(s.TosutilConfig != "" && !path.IsAbs(s.TosutilConfig) && !strings.HasPrefix(s.TosutilConfig, "~/")) {
			return errors.New("invalid remote executable path")
		}
	}
	if enabled == 0 {
		return errors.New("at least one vendor must be enabled")
	}
	if c.LLM != nil {
		return errors.New("llm extraction was removed (it could only return addresses regex already finds); delete the llm section")
	}
	if err := c.Analysis.Validate(c.SSH.User); err != nil {
		return err
	}
	if err := c.Notify.Validate(); err != nil {
		return err
	}
	return nil
}
func safeRelative(s string) bool {
	if s == "" || path.IsAbs(s) || strings.ContainsAny(s, "\r\n\x00\\") {
		return false
	}
	for _, part := range strings.Split(s, "/") {
		if part == ".." {
			return false
		}
	}
	return true
}
func expandHome(s string) string {
	if s == "~" || strings.HasPrefix(s, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			if s == "~" {
				return h
			}
			return filepath.Join(h, strings.TrimPrefix(s, "~/"))
		}
	}
	return s
}
