package mcp

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/WillyV3/cp3/internal/boot"

	"github.com/nats-io/nats.go"
)

func TestUnreachable(t *testing.T) {
	dial := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: network is unreachable")}
	for _, c := range []struct {
		err  error
		want bool
	}{
		{fmt.Errorf("nats connect: %w", dial), true},
		{fmt.Errorf("nats connect: %w", nats.ErrNoServers), true},
		{fmt.Errorf("nats connect: %w", nats.ErrAuthorization), false},
		{errors.New("read token: permission denied"), false},
	} {
		if got := boot.Unreachable(c.err); got != c.want {
			t.Errorf("boot.Unreachable(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

// Claude initializes and calls a tool while the network is down; then the
// network comes back and the server is started exactly once.
func TestServeOffline(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	tr := &transport{in: r, out: &out, deadline: r.SetReadDeadline}
	var up atomic.Bool
	var started atomic.Int32
	done := make(chan struct{})
	go func() {
		serveOffline(tr, errors.New("dial tcp: network is unreachable"), func() error {
			if !up.Load() {
				return errors.New("still down")
			}
			return nil
		}, func() { started.Add(1) })
		close(done)
	}()

	io.WriteString(w, `{"jsonrpc":"2.0","id":1,"method":"initialize"}`+"\n")
	io.WriteString(w, `{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n")
	io.WriteString(w, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`+"\n")
	io.WriteString(w, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_peers"}}`+"\n")
	time.Sleep(6500 * time.Millisecond) // one retry while down
	if started.Load() != 0 {
		t.Fatalf("started while the network was down")
	}
	up.Store(true)
	time.Sleep(6500 * time.Millisecond) // the next retry finds it up
	w.Close()
	<-done

	got := out.String()
	for _, want := range []string{`"id":1`, `not connected to the peer network yet`, `"id":2`, `"send_message"`, `"id":3`, `"isError":true`} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks %s:\n%s", want, got)
		}
	}
	if n := strings.Count(got, "\n"); n != 3 {
		t.Errorf("%d responses, want 3 (the notification gets none)", n)
	}
	if started.Load() < 1 {
		t.Errorf("server never started after the network came back")
	}
}
