package peers

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
)

// Proves the token-auth path used by the fleet NATS: a token-secured server
// accepts the right token (and does JetStream), and rejects no/wrong token.
func TestTokenAuth(t *testing.T) {
	const token = "s3cr3t-fleet-token"
	s, err := natsserver.NewServer(&natsserver.Options{
		Host: "127.0.0.1", Port: -1, JetStream: true,
		StoreDir: t.TempDir(), Authorization: token,
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	go s.Start()
	if !s.ReadyForConnections(10 * time.Second) {
		t.Fatal("server not ready")
	}
	t.Cleanup(s.Shutdown)
	url := s.ClientURL()

	// No token -> rejected.
	if _, err := Connect(url, "", ""); err == nil {
		t.Fatal("expected auth failure with no token")
	}
	// Wrong token -> rejected.
	if _, err := Connect(url, "", "wrong"); err == nil {
		t.Fatal("expected auth failure with wrong token")
	}
	// Token from a file via NATS_TOKEN_FILE (the on-disk secret path) -> connects.
	tf := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tf, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NATS_URL", url)
	t.Setenv("NATS_TOKEN", "")
	t.Setenv("NATS_TOKEN_FILE", tf)
	cf, err := ConnectFromEnv()
	if err != nil {
		t.Fatalf("connect via token file: %v", err)
	}
	cf.Close()

	// Correct token -> connects AND can do JetStream (Setup + Register).
	c, err := Connect(url, "", token)
	if err != nil {
		t.Fatalf("connect with token: %v", err)
	}
	t.Cleanup(c.Close)
	ctx := context.Background()
	if err := c.Setup(ctx); err != nil {
		t.Fatalf("setup with token: %v", err)
	}
	if err := c.Register(ctx, Peer{Agent: "tok-agent"}); err != nil {
		t.Fatalf("register with token: %v", err)
	}
	list, err := c.Peers(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("want 1 peer over token-auth, got %v err=%v", list, err)
	}
}

// Proves file-backed clients survive a broker token rotation via TokenHandler +
// IgnoreAuthErrorAbort, while NATS_TOKEN env clients stay pinned to the env var.
func TestTokenFileReload(t *testing.T) {
	const (
		tok1 = "rotation-token-one"
		tok2 = "rotation-token-two"
		tok3 = "rotation-token-three"
	)

	opts := &natsserver.Options{
		Host: "127.0.0.1", Port: -1, JetStream: true,
		StoreDir: t.TempDir(), Authorization: tok1,
	}
	s, err := natsserver.NewServer(opts)
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	go s.Start()
	if !s.ReadyForConnections(10 * time.Second) {
		t.Fatal("server not ready")
	}
	t.Cleanup(s.Shutdown)
	url := s.ClientURL()

	// Helper: reload broker authorization in-place (no restart).
	reloadToken := func(tok string) {
		t.Helper()
		next := opts.Clone()
		next.Authorization = tok
		if err := s.ReloadOptions(next); err != nil {
			t.Fatalf("reload server options: %v", err)
		}
	}

	writeFile := func(path, val string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, []byte(val+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, path); err != nil {
			t.Fatal(err)
		}
	}

	homeDir := t.TempDir()
	homeTokFile := filepath.Join(homeDir, ".config", "cp3", "token")
	writeFile(homeTokFile, tok1)

	envTokFile := filepath.Join(t.TempDir(), "nats-token")
	writeFile(envTokFile, tok1)

	t.Setenv("NATS_URL", url)
	t.Setenv("NATS_CREDS", "")
	t.Setenv("HOME", homeDir)

	// Client 1: default ~/.config/cp3/token path.
	t.Setenv("NATS_TOKEN", "")
	t.Setenv("NATS_TOKEN_FILE", "")
	homeClient, err := ConnectFromEnv()
	if err != nil {
		t.Fatalf("connect via ~/.config/cp3/token: %v", err)
	}
	t.Cleanup(homeClient.Close)
	homeRec := make(chan struct{}, 4)
	homeClient.OnReconnect(func() {
		select {
		case homeRec <- struct{}{}:
		default:
		}
	})

	// Client 2: explicit NATS_TOKEN_FILE path.
	t.Setenv("NATS_TOKEN_FILE", envTokFile)
	fileClient, err := ConnectFromEnv()
	if err != nil {
		t.Fatalf("connect via NATS_TOKEN_FILE: %v", err)
	}
	t.Cleanup(fileClient.Close)
	fileRec := make(chan struct{}, 4)
	fileClient.OnReconnect(func() {
		select {
		case fileRec <- struct{}{}:
		default:
		}
	})

	// Client 3: static NATS_TOKEN env var (must NOT pick up file updates).
	t.Setenv("NATS_TOKEN", tok1)
	t.Setenv("NATS_TOKEN_FILE", envTokFile)
	envClient, err := ConnectFromEnv()
	if err != nil {
		t.Fatalf("connect via NATS_TOKEN env: %v", err)
	}
	t.Cleanup(envClient.Close)
	envRec := make(chan struct{}, 4)
	envClient.OnReconnect(func() {
		select {
		case envRec <- struct{}{}:
		default:
		}
	})

	// Sanity: initial connect with wrong token still fails fast (no RetryOnFailedConnect).
	t.Setenv("NATS_TOKEN", "wrong-initial-token")
	if c, err := ConnectFromEnv(); err == nil {
		c.Close()
		t.Fatal("expected initial connect with bad token to fail fast")
	}

	waitReconnect := func(name string, ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s did not reconnect within 10s", name)
		}
	}

	// Step 1 (files first, then broker reload): T1 -> T2.
	writeFile(homeTokFile, tok2)
	writeFile(envTokFile, tok2)
	reloadToken(tok2)

	waitReconnect("homeClient (T1->T2)", homeRec)
	waitReconnect("fileClient (T1->T2)", fileRec)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := homeClient.Setup(ctx); err != nil {
		t.Fatalf("homeClient Setup after T2 reload: %v", err)
	}
	if err := fileClient.NATS().FlushTimeout(2 * time.Second); err != nil {
		t.Fatalf("fileClient Flush after T2 reload: %v", err)
	}

	// Verify envClient did NOT pick up the file and is not connected on T2.
	select {
	case <-envRec:
		t.Fatal("NATS_TOKEN env client unexpectedly reconnected after token rotation")
	default:
	}
	if envClient.NATS().IsConnected() {
		t.Fatal("NATS_TOKEN env client is still connected after broker rotated token")
	}
	if err := envClient.NATS().FlushTimeout(500 * time.Millisecond); err == nil {
		t.Fatal("NATS_TOKEN env client flush succeeded after broker rotated token")
	}

	// Step 2 (broker first, past >2 auth errors, then file update): T2 -> T3.
	// Proves IgnoreAuthErrorAbort keeps reconnects alive when the broker rotates
	// before the token file is updated.
	reloadToken(tok3)
	time.Sleep(5 * time.Second) // >2 ReconnectWait(2s) cycles against wrong token
	if homeClient.NATS().IsClosed() {
		t.Fatal("homeClient closed after auth errors; IgnoreAuthErrorAbort not working")
	}
	writeFile(homeTokFile, tok3)
	waitReconnect("homeClient (T2->T3 after auth errors)", homeRec)
	if err := homeClient.NATS().FlushTimeout(2 * time.Second); err != nil {
		t.Fatalf("homeClient Flush after T3 recovery: %v", err)
	}

	// Confirm envClient stayed disconnected across multiple reconnect cycles.
	select {
	case <-envRec:
		t.Fatal("NATS_TOKEN env client unexpectedly reconnected")
	default:
	}
	if envClient.NATS().IsConnected() {
		t.Fatal("NATS_TOKEN env client unexpectedly connected")
	}

	// Fallback: empty or unreadable token file keeps the last good value.
	fbFile := filepath.Join(t.TempDir(), "fallback-token")
	writeFile(fbFile, tok1)
	h := tokenFileHandler(fbFile, tok1)
	writeFile(fbFile, tok2)
	if h() != tok2 {
		t.Fatal("tokenFileHandler did not pick up updated token")
	}
	if err := os.WriteFile(fbFile, []byte("  \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if h() != tok2 {
		t.Fatal("tokenFileHandler did not fall back to last good value on empty file")
	}
	if err := os.Remove(fbFile); err != nil {
		t.Fatal(err)
	}
	if h() != tok2 {
		t.Fatal("tokenFileHandler did not fall back to last good value on missing file")
	}
}
