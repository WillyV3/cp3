// fakeclaude stands in for a live claude process in restore tests: it ignores
// its arguments (so they stay visible in /proc/<pid>/cmdline) and sleeps.
package main

import "time"

func main() { time.Sleep(10 * time.Minute) }
