package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"golang.org/x/crypto/ssh"
	"gopkg.in/yaml.v3"
)

func TestCLIChild(t *testing.T) {
	filename := os.Getenv("YUNZHUN_TEST_CONFIG")
	if filename == "" {
		t.Skip("subprocess only")
	}
	b, err := os.ReadFile(os.Getenv("YUNZHUN_TEST_CA"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(b) {
		t.Fatal("bad test CA")
	}
	x509.SetFallbackRoots(roots)
	args := []string{"-c", filename}
	if os.Getenv("YUNZHUN_TEST_EXECUTE") == "1" {
		args = append(args, "-execute")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := runCLI(ctx, args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(7)
	}
}
func tlsMailServer(t *testing.T) (string, int, string) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "local-test"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, template, template, public, private)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	ca := filepath.Join(t.TempDir(), "test-ca.pem")
	os.WriteFile(ca, certPEM, 0600)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	backend := imapmemserver.New()
	user := imapmemserver.NewUser("test", "test-mail-password")
	if err := user.Create("INBOX", nil); err != nil {
		t.Fatal(err)
	}
	raw := "From: sender@example.com\r\nSubject: Delivery\r\nContent-Type: text/plain\r\n\r\noss://bucket/data\r\n"
	if _, err := user.Append("INBOX", mailLiteral{strings.NewReader(raw), int64(len(raw))}, &imap.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
	backend.AddUser(user)
	second := imapmemserver.NewUser("second", "second-test-code")
	if err := second.Create("INBOX", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := second.Append("INBOX", mailLiteral{strings.NewReader(raw), int64(len(raw))}, &imap.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
	backend.AddUser(second)
	server := imapserver.New(&imapserver.Options{NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
		return backend.NewSession(), nil, nil
	}})
	go server.Serve(ln)
	t.Cleanup(func() { server.Close() })
	host, p, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(p)
	return host, port, ca
}
func TestCLIEnvConfigTLSAndSSHIntegration(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint("remote-failure-", fail), func(t *testing.T) {
			host, port, ca := tlsMailServer(t)
			var executions atomic.Int32
			sshCfg := localSSH(t, func(cmd string, ch ssh.Channel) (int, string) {
				if strings.HasPrefix(cmd, "cat -- ") {
					return 0, "oss-dir oss://bucket/old\n"
				}
				if strings.Contains(cmd, "cat >") {
					io.Copy(io.Discard, ch)
					return 0, ""
				}
				executions.Add(1)
				if fail {
					return 67, "checksum failed"
				}
				return 0, "verified fixture"
			})
			cfg := testConfig(t)
			cfg.Mailbox.Host = host
			cfg.Mailbox.Port = port
			cfg.Mailbox.User = "test"
			cfg.Mailbox.PasswordEnv = "YUNZHUN_TEST_MAIL_PASSWORD"
			cfg.Mailbox.SeenFilter = "UNSEEN"
			second := cfg.Mailbox
			second.User = "second"
			second.PasswordEnv = "YUNZHUN_TEST_SECOND_AUTH"
			t.Setenv(second.PasswordEnv, "second-test-code")
			cfg.Mailboxes = []MailboxCfg{cfg.Mailbox, second}
			cfg.Mailbox = MailboxCfg{}
			cfg.SSH = sshCfg
			cfg.SSH.PasswordEnv = "YUNZHUN_TEST_SSH_PASSWORD"
			cfg.Runtime.DryRun = true
			cfg.Runtime.MaxAttempts = 1
			cfg.Runtime.EnvFile = ".env"
			cfg.Runtime.LogFile = "logs/test.log"
			cfg.Runtime.StateFile = "state/tasks.json"
			root := t.TempDir()
			filename := filepath.Join(root, "config.yaml")
			b, _ := yaml.Marshal(cfg)
			os.WriteFile(filename, b, 0600)
			os.WriteFile(filepath.Join(root, ".env"), []byte("YUNZHUN_TEST_MAIL_PASSWORD=test-mail-password\nYUNZHUN_TEST_SSH_PASSWORD=test-ssh-password\n"), 0600)
			child := func(execute bool) error {
				cmd := exec.Command(os.Args[0], "-test.run=^TestCLIChild$", "-test.v")
				cmd.Dir = t.TempDir() // Configuration-relative .env/state/log paths must work under cron's unrelated cwd.
				for _, entry := range os.Environ() {
					if !strings.HasPrefix(entry, "YUNZHUN_TEST_MAIL_PASSWORD=") && !strings.HasPrefix(entry, "YUNZHUN_TEST_SSH_PASSWORD=") {
						cmd.Env = append(cmd.Env, entry)
					}
				}
				cmd.Env = append(cmd.Env, "YUNZHUN_TEST_CONFIG="+filename, "YUNZHUN_TEST_CA="+ca, "SSH_AUTH_SOCK=", "GODEBUG="+os.Getenv("GODEBUG")+",x509usefallbackroots=1", "GORACE=atexit_sleep_ms=0")
				if execute {
					cmd.Env = append(cmd.Env, "YUNZHUN_TEST_EXECUTE=1")
				} else {
					cmd.Env = append(cmd.Env, "YUNZHUN_TEST_EXECUTE=0")
				}
				out, err := cmd.CombinedOutput()
				t.Logf("CLI execute=%v: %s", execute, out)
				return err
			}
			if err := child(false); err != nil {
				t.Fatal(err)
			}
			if executions.Load() != 0 {
				t.Fatal("dry-run connected remote job")
			}
			stateFile := filepath.Join(root, "state", "tasks.json")
			if _, err := os.Stat(stateFile); !os.IsNotExist(err) {
				t.Fatal("dry-run wrote state", err)
			}
			err := child(true)
			if fail && err == nil {
				t.Fatal("CLI swallowed download failure")
			}
			if !fail && err != nil {
				t.Fatal(err)
			}
			if executions.Load() != 1 {
				t.Fatal(executions.Load())
			}
			state, err := LoadState(stateFile)
			if err != nil {
				t.Fatal(err)
			}
			if len(state.Tasks) != 1 || len(state.Messages) != 2 {
				t.Fatal(state)
			}
			for _, message := range state.Messages {
				if message.Acknowledged == fail {
					t.Fatal("incorrect acknowledgement", message)
				}
			}
			if !fail {
				if err := child(true); err != nil {
					t.Fatal(err)
				}
				if executions.Load() != 1 {
					t.Fatal("duplicate remote job")
				}
			}
		})
	}
}
