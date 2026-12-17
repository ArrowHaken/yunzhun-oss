package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func localSSH(t *testing.T, exec func(string, ssh.Channel) (int, string)) SSHCfg {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	config := &ssh.ServerConfig{NoClientAuth: true}
	config.AddHostKey(signer)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			raw, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				conn, channels, requests, err := ssh.NewServerConn(raw, config)
				if err != nil {
					raw.Close()
					return
				}
				defer conn.Close()
				go ssh.DiscardRequests(requests)
				for incoming := range channels {
					ch, requests, err := incoming.Accept()
					if err != nil {
						return
					}
					go func() {
						defer ch.Close()
						for req := range requests {
							if req.Type != "exec" {
								req.Reply(false, nil)
								continue
							}
							var cmd struct{ Command string }
							ssh.Unmarshal(req.Payload, &cmd)
							req.Reply(true, nil)
							code, out := exec(cmd.Command, ch)
							io.WriteString(ch, out)
							ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(code)}))
							return
						}
					}()
				}
			}()
		}
	}()
	host, p, _ := net.SplitHostPort(listener.Addr().String())
	port, _ := strconv.Atoi(p)
	filename := filepath.Join(t.TempDir(), "known_hosts")
	os.WriteFile(filename, []byte(knownhosts.Line([]string{knownhosts.Normalize(listener.Addr().String())}, signer.PublicKey())+"\n"), 0600)
	return SSHCfg{Host: host, Port: port, User: "test", KnownHosts: filename, TimeoutSec: 3}
}
func connectTestSSH(t *testing.T, cfg SSHCfg) *SSH {
	t.Helper()
	t.Setenv("SSH_AUTH_SOCK", "")
	s, err := NewSSH(context.Background(), cfg, "test-password")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}
func TestSSHHostKeyVerification(t *testing.T) {
	cfg := localSSH(t, func(string, ssh.Channel) (int, string) { return 0, "ok" })
	s := connectTestSSH(t, cfg)
	result, err := s.Run(context.Background(), "echo ok", 2)
	if err != nil || result.Stdout != "ok" {
		t.Fatal(result, err)
	}
	os.WriteFile(cfg.KnownHosts, nil, 0600)
	if bad, err := NewSSH(context.Background(), cfg, "password"); err == nil {
		bad.Close()
		t.Fatal("accepted unknown host key")
	}
}
func TestSSHCommandDeadline(t *testing.T) {
	cfg := localSSH(t, func(string, ssh.Channel) (int, string) { time.Sleep(1500 * time.Millisecond); return 0, "late" })
	s := connectTestSSH(t, cfg)
	start := time.Now()
	_, err := s.Run(context.Background(), "slow", 1)
	if err == nil || time.Since(start) > 1400*time.Millisecond || !strings.Contains(err.Error(), ErrRemoteUncertain.Error()) {
		t.Fatal(err, time.Since(start))
	}
}
func TestSSHBoundedLogsAndFileReads(t *testing.T) {
	cfg := localSSH(t, func(string, ssh.Channel) (int, string) { return 0, strings.Repeat("x", 1<<20) })
	s := connectTestSSH(t, cfg)
	result, err := s.Run(context.Background(), "large", 2)
	if err != nil || !result.Truncated || len(result.Stdout) != 64<<10 {
		t.Fatal(result, err)
	}
	if _, err = s.ReadFile(context.Background(), "/large"); err == nil {
		t.Fatal("accepted truncated template")
	}
}
func TestSSHWriteUsesStdin(t *testing.T) {
	received := make(chan string, 1)
	cfg := localSSH(t, func(cmd string, ch ssh.Channel) (int, string) {
		b, _ := io.ReadAll(ch)
		received <- string(b)
		if !strings.Contains(cmd, "set -C") {
			return 1, "missing exclusive write"
		}
		return 0, ""
	})
	s := connectTestSSH(t, cfg)
	if err := s.WriteFile(context.Background(), "/tmp/config", "oss-dir oss://bucket/path\n"); err != nil {
		t.Fatal(err)
	}
	if got := <-received; got != "oss-dir oss://bucket/path\n" {
		t.Fatal(got)
	}
}
