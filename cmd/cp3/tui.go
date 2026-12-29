package main

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/WillyV3/cp3/internal/tui"
)

func cmdTUI(args []string) {
	fs := flag.NewFlagSet("tui", flag.ExitOnError)
	as := fs.String("as", "", "sender name for messages sent from the TUI (default: caller identity or operator)")
	palette := fs.String("palette", "auto", "colour palette: auto | dark | light | terminal")
	ascii := fs.Bool("ascii", false, "use plain ASCII indicators instead of Unicode")
	dump := fs.Bool("dump", false, "render one snapshot frame to stdout and exit")
	color := fs.Bool("color", false, "force TrueColor ANSI output with --dump")
	width := fs.Int("width", 124, "frame width for --dump")
	height := fs.Int("height", 30, "frame height for --dump")
	sel := fs.String("select", "", "initial peer name to select")
	fs.Parse(args)

	sender := cmp.Or(*as, callerIdentity(), "operator")
	c := connect()
	defer c.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := c.Setup(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "setup:", err)
		os.Exit(1)
	}

	opts := tui.Options{
		Sender:       sender,
		LocalVersion: version,
		Palette:      tui.PaletteSource(*palette),
		ASCII:        *ascii,
		Width:        *width,
		Height:       *height,
		Select:       *sel,
		Color:        *color,
	}

	if *dump {
		frame, err := tui.Dump(ctx, c, opts)
		if err != nil {
			fmt.Fprintln(os.Stderr, "tui --dump:", err)
			os.Exit(1)
		}
		fmt.Println(frame)
		return
	}

	if err := tui.Run(ctx, c, opts); err != nil {
		fmt.Fprintln(os.Stderr, "tui:", err)
		os.Exit(1)
	}
}
