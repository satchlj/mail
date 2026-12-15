// unified-mail is the standalone, standard-library-only agent client.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/satchlj/mail/internal/mailcli"
)

var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(mailcli.Run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr, version))
}
