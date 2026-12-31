// Command gm-reader lets Claude read (and, if you allow it, send) your Google
// Messages conversations. See README.md and SETUP.md.
package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/rs/zerolog"
)

func nopLog() zerolog.Logger { return zerolog.Nop() }

// version is set at build time with -ldflags "-X main.version=v1.2.3".
var version = "dev"

const usage = `gm-reader %s: Google Messages for Claude

Usage:
  gm-reader setup                   Set up or update gm-reader (same as double-clicking it)
  gm-reader pair                    Pair with your phone (one time)
  gm-reader pair --refresh-cookies  Sign in to Google again without re-pairing
  gm-reader setup-claude            Add gm-reader to Claude Desktop (and show the Claude Code command)
  gm-reader serve                   Run the MCP server (Claude starts this for you)
  gm-reader settings                Show or change what Claude is allowed to do
  gm-reader automation              The new-text hook (for building an assistant)
  gm-reader status                  Show pairing and cache status (no network)
  gm-reader forget                  Delete the pairing and cache from this computer
  gm-reader version                 Print the version

Shared server (Linux, see docs/SERVER.md):
  gm-reader serve --http            Run the always-on server
  gm-reader token                   Add, change, revoke and list agents' tokens
  gm-reader log                     Show the action log (never message text)
  gm-reader backup / restore        Save or bring back tokens, settings and the log

Run "gm-reader <command> -h" for options.
`

func main() {
	privateFiles()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if len(os.Args) < 2 {
		// Double-clicked: run the guided setup and keep the window open at
		// the end. If a program (not a person) started gm-reader without a
		// command, show the usage instead of waiting for answers.
		if !stdinIsTerminal() {
			fmt.Fprintf(os.Stderr, usage, version)
			os.Exit(2)
		}
		err := runSetup(ctx, nil)
		if err != nil {
			fmt.Fprintln(os.Stderr, "\nSetup stopped:", err)
		}
		ask("\nPress Enter to close this window.")
		if err != nil {
			os.Exit(1)
		}
		return
	}
	cmd, args := os.Args[1], os.Args[2:]
	var err error
	switch cmd {
	case "setup":
		err = runSetup(ctx, args)
	case "pair":
		err = runPair(ctx, args)
	case "serve":
		err = runServe(ctx, args)
	case "setup-claude":
		err = runSetupClaude(args)
	case "settings":
		err = runSettings(ctx, args)
	case "automation":
		err = runAutomation(ctx, args)
	case "status":
		err = runStatus(args)
	case "forget":
		err = runForget(args)
	case "token":
		err = runToken(args)
	case "log":
		err = runLog(args)
	case "backup":
		err = runBackup(args)
	case "restore":
		err = runRestore(args)
	case "note-key-expiry":
		err = runNoteKeyExpiry(args)
	case "health":
		err = runHealth(ctx, args)
	case "version", "--version", "-v":
		fmt.Println("gm-reader", version)
	case "help", "-h", "--help":
		fmt.Printf(usage, version)
	default:
		fmt.Fprintf(os.Stderr, "Unknown command %q.\n\n", cmd)
		fmt.Printf(usage, version)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "\nError:", err)
		os.Exit(1)
	}
}

var stdin = bufio.NewReader(os.Stdin)

// ask prints a question and returns the trimmed answer.
func ask(question string) string {
	fmt.Print(question)
	line, _ := stdin.ReadString('\n')
	return strings.TrimSpace(line)
}

// yes asks a yes/no question; anything but y/yes counts as no.
func yes(question string) bool {
	a := strings.ToLower(ask(question + " [y/N]: "))
	return a == "y" || a == "yes"
}
