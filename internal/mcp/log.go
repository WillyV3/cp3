package mcp

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// logf writes one line to this machine's cp3 log file and to stderr. Claude
// Code keeps a server's stderr only from its first moments, so the file is
// the record of why a session lost, re-claimed or replaced something. Lines
// name messages by id and never carry their text.
func logf(format string, a ...any) {
	line := "[cp3-mcp] " + fmt.Sprintf(format, a...)
	defer fmt.Fprintln(os.Stderr, line)
	path := LogPath()
	if path == "" || os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return
	}
	// ponytail: one old file kept, no rotation scheme. Opened per line: lines
	// are rare, and a held descriptor would keep writing to the renamed file.
	if fi, err := os.Stat(path); err == nil && fi.Size() > 4<<20 {
		os.Rename(path, path+".1")
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s pid=%d %s\n", time.Now().Format(time.RFC3339), os.Getpid(), line)
}

// LogPath is the file every cp3 mcp on this machine appends to.
func LogPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "share", "cp3", "mcp.log")
}
