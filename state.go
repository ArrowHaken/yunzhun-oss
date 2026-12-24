package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const stateVersion = 2
const (
	taskPending = "pending"
	taskRunning = "running"
	taskFailed  = "failed"
	taskBlocked = "blocked"
	taskDone    = "done"
)

type Task struct {
	ID              string           `json:"id"`
	Vendor          string           `json:"vendor"`
	Address         string           `json:"address"`
	OutputDir       string           `json:"output_dir,omitempty"`
	StandardizedDir string           `json:"standardized_dir,omitempty"`
	BatchKey        string           `json:"batch_key,omitempty"`
	EstimatedGB     float64          `json:"estimated_gb,omitempty"`
	DeclaredCount   int              `json:"declared_sample_count,omitempty"`
	IsSupplement    bool             `json:"is_supplement,omitempty"`
	Samples         []SampleCodeInfo `json:"samples,omitempty"`
	UnknownSamples  []string         `json:"unknown_samples,omitempty"`
	SourceMailKey   string           `json:"source_mail_key,omitempty"`
	SourceMailbox   string           `json:"source_mailbox,omitempty"`
	SourceUID       string           `json:"source_uid,omitempty"`
	SourceSubject   string           `json:"source_subject,omitempty"`
	SourceSender    string           `json:"source_sender,omitempty"`
	SourceDate      string           `json:"source_date,omitempty"`
	NotifiedAt      string           `json:"notified_at,omitempty"`
	DiskHeldSince   string           `json:"disk_held_since,omitempty"`
	DiskAlertedAt   string           `json:"disk_alerted_at,omitempty"`
	ManualIgnored   bool             `json:"manual_ignored,omitempty"`
	Status          string           `json:"status"`
	Attempts        int              `json:"attempts"`
	Error           string           `json:"error,omitempty"`
	UpdatedAt       time.Time        `json:"updated_at"`
	Creds           *RuntimeCreds    `json:"-"` // Transient credentials extracted from email; never persisted to disk.
}
type MessageState struct {
	Scope        string    `json:"scope"`
	UID          string    `json:"uid"`
	Mailbox      string    `json:"mailbox,omitempty"`
	Subject      string    `json:"subject,omitempty"`
	Sender       string    `json:"sender,omitempty"`
	Date         string    `json:"date,omitempty"`
	Decision     string    `json:"decision,omitempty"`      // accepted / filtered / baseline / blocked
	FilterReason string    `json:"filter_reason,omitempty"` // Human-readable filter/block explanation
	RecordedAt   time.Time `json:"recorded_at,omitempty"`
	Tasks        []string  `json:"tasks"`
	Ignored      bool      `json:"ignored,omitempty"`
	Acknowledged bool      `json:"acknowledged,omitempty"`
	Error        string    `json:"error,omitempty"` // non-empty: extraction blocked until -retry-failed
}
type State struct {
	Version  int                      `json:"version"`
	Scope    string                   `json:"execution_scope"`
	Tasks    map[string]*Task         `json:"tasks"`
	Messages map[string]*MessageState `json:"messages"`
}

func newState() *State {
	return &State{Version: stateVersion, Tasks: map[string]*Task{}, Messages: map[string]*MessageState{}}
}
func LoadState(filename string) (*State, error) {
	b, err := os.ReadFile(filename)
	if errors.Is(err, os.ErrNotExist) {
		return newState(), nil
	}
	if err != nil {
		return nil, err
	}
	var s State
	if err = json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("corrupt state %s: %w", filename, err)
	}
	if s.Version != stateVersion {
		return nil, fmt.Errorf("unsupported state version %d; preserve the old file for inspection and use a separate state_file", s.Version)
	}
	if s.Tasks == nil || s.Messages == nil {
		return nil, errors.New("state is missing tasks/messages")
	}
	for id, t := range s.Tasks {
		if t == nil || id != t.ID || len(id) != 64 || t.Attempts < 0 {
			return nil, errors.New("invalid task in state")
		}
		if v, err := hex.DecodeString(id); err != nil || len(v) != 32 {
			return nil, errors.New("invalid task identifier")
		}
		switch t.Status {
		case taskPending, taskRunning, taskFailed, taskBlocked, taskDone:
		default:
			return nil, fmt.Errorf("invalid task status %q", t.Status)
		}
	}
	for _, m := range s.Messages {
		if m == nil {
			return nil, errors.New("invalid message state")
		}
		for _, id := range m.Tasks {
			if s.Tasks[id] == nil {
				return nil, errors.New("message references a missing task")
			}
		}
	}
	return &s, nil
}
func (s *State) Save(filename string) error {
	if err := os.MkdirAll(filepath.Dir(filename), 0700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(filename), ".tasks-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	defer f.Close()
	if _, err = f.Write(b); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmp, filename); err != nil {
		return err
	}
	return syncDir(filepath.Dir(filename))
}
func digest(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		fmt.Fprintf(h, "%d:%s", len(p), p)
	}
	return hex.EncodeToString(h.Sum(nil))
}
func executionScope(c *Config) string {
	servers := map[string]VendorServerCfg{}
	for name, v := range c.Vendors {
		if v != nil {
			servers[name] = v.Server
		}
	}
	b, _ := json.Marshal(servers)
	return digest(c.SSH.Host, fmt.Sprint(c.SSH.Port), c.SSH.User, string(b))
}
func (s *State) messageDone(m *MessageState) bool {
	if m.Ignored {
		return false
	}
	if len(m.Tasks) == 0 {
		return false
	}
	for _, id := range m.Tasks {
		if t := s.Tasks[id]; t == nil || t.Status != taskDone {
			return false
		}
	}
	return true
}
