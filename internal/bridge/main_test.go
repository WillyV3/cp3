package bridge

import (
	"os"
	"testing"
)

// HOME is a scratch directory: a claim keeps a host id in the data directory,
// and the developer's own machine should not get one from a test run.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "cp3-test")
	if err != nil {
		panic(err)
	}
	os.Setenv("HOME", home)
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}
