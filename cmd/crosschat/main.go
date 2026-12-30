// Command crosschat keeps one record of every Claude Code, Codex, OpenCode and omp
// chat on this machine and lets any chat message any other by name.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/rezzminator/crosschat/internal/cli"
	"github.com/rezzminator/crosschat/internal/jsonlog"
)

// version is set at release build time (-ldflags "-X main.version=...").
var version = "dev"

func main() {
	jsonlog.Version = version
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cli.Run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr, version)
	stop()
	os.Exit(code)
}
