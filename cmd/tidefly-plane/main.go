package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/tidefly-oss/tidefly-plane/internal/bootstrap"
	"github.com/tidefly-oss/tidefly-plane/internal/system"
)

var migrateOnly = flag.Bool("migrate-only", false, "run database migrations and exit")

func main() {
	// Special one-shot mode: this same binary/image is used as the companion
	// updater container's entrypoint during self-update (see
	// system.spawnSelfUpdateHelper). Must be checked before flag.Parse()/
	// bootstrap, since the helper container has no DB config and shouldn't
	// touch normal app initialization at all.
	if len(os.Args) > 1 && os.Args[1] == "--self-update-finish" {
		system.RunSelfUpdateFinish()
		return
	}

	flag.Parse()
	if err := run(); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "fatal: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	app, cleanup, err := bootstrap.InitializeApp()
	if err != nil {
		return fmt.Errorf("init: %w", err)
	}
	defer cleanup()

	if *migrateOnly {
		fmt.Println("Migrations completed successfully.")
		return nil
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return app.Run(ctx)
}
