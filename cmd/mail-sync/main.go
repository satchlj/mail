package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/satchlj/mail/internal/mailsync"
)

func main() {
	app, err := mailsync.NewApp()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(mailsync.ExitFailed)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(app.Run(ctx, os.Args[1:], os.Stderr))
}
