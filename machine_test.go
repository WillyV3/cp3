package peers

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

func TestMachine(t *testing.T) {
	m := Machine()
	if runtime.GOOS == "darwin" {
		b, err := exec.Command("scutil", "--get", "LocalHostName").Output()
		if want := strings.TrimSpace(string(b)); err != nil || m != want {
			t.Fatalf("Machine() = %q, want the LocalHostName %q (%v)", m, want, err)
		}
		return
	}
	if h, _ := os.Hostname(); m != h {
		t.Fatalf("Machine() = %q, want os.Hostname %q", m, h)
	}
}

// A record written under any name this box has gone by is this box's.
func TestSameMachine(t *testing.T) {
	me := Machine()
	h, _ := os.Hostname()
	for recorded, want := range map[string]bool{
		me:            true,
		me + ".local": true,
		h:             true,
		"other-box":   false,
	} {
		if got := SameMachine(recorded, me); got != want {
			t.Errorf("SameMachine(%q, %q) = %v, want %v", recorded, me, got, want)
		}
	}
	if SameMachine(h, "some-other-claimant") && h != "some-other-claimant" {
		t.Error("a claimant naming another box got this box's aliases")
	}
	if SameMachine(me, "") || SameMachine("", me) {
		t.Error("SameMachine matched a named machine against an empty one")
	}
}

func TestResolveDarwinMachineFailsLoudlyAndPinsOnceResolved(t *testing.T) {
	darwinMachineMu.Lock()
	origFn, origVal, origWarn := darwinLocalHostName, darwinMachineVal, darwinMachineWarned
	darwinMachineVal, darwinMachineWarned = "", false
	darwinMachineMu.Unlock()
	t.Cleanup(func() {
		darwinMachineMu.Lock()
		darwinLocalHostName, darwinMachineVal, darwinMachineWarned = origFn, origVal, origWarn
		darwinMachineMu.Unlock()
	})

	// 1. Timeout / failure before any value is cached returns an error and "" (never os.Hostname).
	calls := 0
	darwinLocalHostName = func() (string, error) {
		calls++
		return "", context.DeadlineExceeded
	}
	got, err := resolveDarwinMachine()
	if !errors.Is(err, context.DeadlineExceeded) || got != "" {
		t.Fatalf("on scutil timeout want (\"\", DeadlineExceeded), got (%q, %v)", got, err)
	}

	// 2. Once scutil succeeds, the name is pinned in memory and later scutil timeouts cannot flip it.
	darwinLocalHostName = func() (string, error) {
		calls++
		return "laptop-one", nil
	}
	got, err = resolveDarwinMachine()
	if err != nil || got != "laptop-one" {
		t.Fatalf("want (laptop-one, nil), got (%q, %v)", got, err)
	}
	darwinLocalHostName = func() (string, error) {
		calls++
		return "", context.DeadlineExceeded
	}
	for range 3 {
		got, err = resolveDarwinMachine()
		if err != nil || got != "laptop-one" {
			t.Fatalf("pinned name drifted to (%q, %v)", got, err)
		}
	}
	if calls != 2 {
		t.Fatalf("scutil called %d times, want 2 (1 failed + 1 cached)", calls)
	}
}

// The Mac case of 2026-12-21: a session that died before a reboot left its
// record under "<name>.local"; after the reboot this box says "<name>". Its
// replacement must still prove the old holder dead.
func TestADeadHolderUnderThisBoxsOldNameIsDead(t *testing.T) {
	me := Peer{Host: "h-1", Boot: "boot-2", Machine: Machine()}
	old := Peer{Host: "h-1", Boot: "boot-1", Machine: Machine() + ".local", PID: os.Getpid()}
	if !old.deadFor(me) {
		t.Fatal("a holder recorded under this box's .local name, from before a reboot, was not proved dead")
	}
}
