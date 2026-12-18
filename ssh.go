package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

var ErrRemoteUncertain = errors.New("remote command completion is unknown")

type Remote interface {
	Run(context.Context, string, int) (*RunResult, error)
	ReadFile(context.Context, string) (string, error)
	WriteFile(context.Context, string, string) error
	Close()
}
type SSH struct {
	client    *ssh.Client
	agentConn net.Conn
}

func NewSSH(ctx context.Context, cfg SSHCfg, password string) (*SSH, error) {
	callback, err := knownhosts.New(cfg.KnownHosts)
	if err != nil {
		return nil, fmt.Errorf("known_hosts: %w", err)
	}
	var auth []ssh.AuthMethod
	var agentConn net.Conn
	if cfg.KeyFile != "" {
		b, err := os.ReadFile(cfg.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("SSH key: %w", err)
		}
		signer, err := ssh.ParsePrivateKey(b)
		if _, ok := err.(*ssh.PassphraseMissingError); ok {
			signer, err = ssh.ParsePrivateKeyWithPassphrase(b, []byte(os.Getenv("SSH_KEY_PASSPHRASE")))
		}
		if err != nil {
			return nil, fmt.Errorf("SSH key: %w", err)
		}
		auth = append(auth, ssh.PublicKeys(signer))
	} else if socket := os.Getenv("SSH_AUTH_SOCK"); socket != "" {
		agentConn, err = net.DialTimeout("unix", socket, time.Duration(cfg.TimeoutSec)*time.Second)
		if err != nil {
			return nil, fmt.Errorf("SSH agent: %w", err)
		}
		auth = append(auth, ssh.PublicKeysCallback(agent.NewClient(agentConn).Signers))
	}
	if password != "" {
		auth = append(auth, ssh.Password(password))
	}
	closeAgent := func() {
		if agentConn != nil {
			agentConn.Close()
		}
	}
	if len(auth) == 0 {
		closeAgent()
		return nil, errors.New("no SSH key, agent, or password configured")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(cfg.TimeoutSec)*time.Second)
	defer cancel()
	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		closeAgent()
		return nil, err
	}
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	config := &ssh.ClientConfig{User: cfg.User, Auth: auth, HostKeyCallback: callback}
	c, ch, req, err := ssh.NewClientConn(conn, addr, config)
	if err != nil {
		conn.Close()
		closeAgent()
		return nil, err
	}
	if !stop() {
		c.Close()
		closeAgent()
		return nil, ctx.Err()
	}
	_ = conn.SetDeadline(time.Time{})
	return &SSH{client: ssh.NewClient(c, ch, req), agentConn: agentConn}, nil
}
func (s *SSH) Close() {
	if s == nil {
		return
	}
	if s.client != nil {
		_ = s.client.Close()
	}
	if s.agentConn != nil {
		_ = s.agentConn.Close()
	}
}

type RunResult struct {
	RC             int
	Stdout, Stderr string
	Truncated      bool
}
type tailBuffer struct {
	mu        sync.Mutex
	data      []byte
	limit     int
	truncated bool
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if len(b.data)+n > b.limit {
		b.truncated = true
	}
	if n >= b.limit {
		b.data = append(b.data[:0], p[n-b.limit:]...)
	} else {
		if drop := len(b.data) + n - b.limit; drop > 0 {
			b.data = append(b.data[:0], b.data[drop:]...)
		}
		b.data = append(b.data, p...)
	}
	return n, nil
}
func (b *tailBuffer) snapshot() (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.data), b.truncated
}
func (s *SSH) execute(ctx context.Context, cmd string, timeoutSec int, input io.Reader) (*RunResult, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()
	var stdout, stderr = tailBuffer{limit: 64 << 10}, tailBuffer{limit: 64 << 10}
	done := make(chan error, 1)
	go func() {
		session, err := s.client.NewSession()
		if err != nil {
			done <- err
			return
		}
		defer session.Close()
		session.Stdin = input
		session.Stdout = &stdout
		session.Stderr = &stderr
		done <- session.Run(cmd)
	}()
	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		s.Close()
		return nil, fmt.Errorf("%w: %v; remote lock remains authoritative", ErrRemoteUncertain, ctx.Err())
	}
	out, ot := stdout.snapshot()
	e, et := stderr.snapshot()
	r := &RunResult{Stdout: out, Stderr: e, Truncated: ot || et}
	if err != nil {
		var exit *ssh.ExitError
		if errors.As(err, &exit) {
			r.RC = exit.ExitStatus()
			return r, nil
		}
		s.Close()
		return nil, fmt.Errorf("%w: %v", ErrRemoteUncertain, err)
	}
	return r, nil
}
func (s *SSH) Run(ctx context.Context, cmd string, timeoutSec int) (*RunResult, error) {
	return s.execute(ctx, cmd, timeoutSec, nil)
}
func (s *SSH) ReadFile(ctx context.Context, filename string) (string, error) {
	r, err := s.Run(ctx, "cat -- "+shellQuote(filename), 60)
	if err != nil {
		return "", err
	}
	if r.RC != 0 {
		return "", fmt.Errorf("read remote file: rc=%d %s", r.RC, r.Stderr)
	}
	if r.Truncated {
		return "", errors.New("remote file exceeds read limit")
	}
	return r.Stdout, nil
}

// BoundedByteReader is an optional extension implemented by *SSH for reading larger
// deliverable artifacts (such as Cell Ranger web_summary.html up to maxBytes) from byte 0.
type BoundedByteReader interface {
	ReadFileBytes(ctx context.Context, filename string, maxBytes int64) ([]byte, error)
}

type headLimitBuffer struct {
	mu       sync.Mutex
	data     []byte
	limit    int64
	overflow bool
}

func (b *headLimitBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.overflow {
		return len(p), nil
	}
	rem := b.limit - int64(len(b.data))
	if int64(len(p)) > rem {
		if rem > 0 {
			b.data = append(b.data, p[:rem]...)
		}
		b.overflow = true
		return len(p), nil
	}
	b.data = append(b.data, p...)
	return len(p), nil
}

func (s *SSH) ReadFileBytes(ctx context.Context, filename string, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = 16 << 20
	}
	ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	var stdout headLimitBuffer
	stdout.limit = maxBytes
	var stderr = tailBuffer{limit: 16 << 10}
	done := make(chan error, 1)
	go func() {
		session, err := s.client.NewSession()
		if err != nil {
			done <- err
			return
		}
		defer session.Close()
		session.Stdout = &stdout
		session.Stderr = &stderr
		done <- session.Run("cat -- " + shellQuote(filename))
	}()
	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err != nil {
		eOut, _ := stderr.snapshot()
		return nil, fmt.Errorf("read remote bytes %s: %v %s", filename, err, strings.TrimSpace(eOut))
	}
	if stdout.overflow {
		return nil, fmt.Errorf("remote file %s exceeds %d bytes limit", filename, maxBytes)
	}
	return stdout.data, nil
}
func (s *SSH) WriteFile(ctx context.Context, filename, content string) error {
	r, err := s.execute(ctx, "umask 077; set -C; cat > "+shellQuote(filename), 60, strings.NewReader(content))
	if err != nil {
		return err
	}
	if r.RC != 0 {
		return fmt.Errorf("write remote file: rc=%d %s", r.RC, r.Stderr)
	}
	return nil
}
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'" }
func remotePath(s string) string {
	if strings.HasPrefix(s, "~/") {
		return `"$HOME"/` + shellQuote(strings.TrimPrefix(s, "~/"))
	}
	return shellQuote(s)
}
