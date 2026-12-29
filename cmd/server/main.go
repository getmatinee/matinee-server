// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Matinee server
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/getmatinee/matinee-server/internal/api"
	"github.com/getmatinee/matinee-server/internal/config"
	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/logbuffer"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "migrate-db" {
		runMigrateDB(os.Args[2:])
		return
	}

	logbuffer.InstallGlobalLogger()
	cfg, err := config.Load()
	if err != nil {
		log.Printf("Could not load configuration: %v", err)
		os.Exit(1)
	}
	if err := runServer(cfg); err != nil {
		log.Printf("Server stopped: %v", err)
		os.Exit(1)
	}
}

func runServer(cfg *config.Config) error {
	db, err := database.NewConnection(cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("connect to database: %w", err)
	}
	defer database.Close(db)

	if err := database.RunMigrations(db); err != nil {
		return fmt.Errorf("run migrations: %w", err)
	}
	if err := api.EnsureListingIndexes(db); err != nil {
		return fmt.Errorf("listing indexes: %w", err)
	}

	server := api.NewServer(cfg, db)

	// SIGTERM drains the server and returns normally, so the deferred database close still checkpoints the WAL
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	log.Printf("Server starting on port %s", cfg.Port)
	if err := server.Start(ctx, ":"+cfg.Port); err != nil {
		return err
	}
	log.Printf("Server shut down")
	return nil
}

// Copies the database between the two backends and prints the DATABASE_URL to use afterwards
func runMigrateDB(args []string) {
	flags := flag.NewFlagSet("migrate-db", flag.ExitOnError)
	from := flags.String("from", "", "DATABASE_URL of the source, postgres://... or sqlite:///path")
	to := flags.String("to", "sqlite://"+database.DefaultSQLitePath, "DATABASE_URL of the target, on the other backend")
	_ = flags.Parse(args)

	if *from == "" {
		*from = os.Getenv("DATABASE_URL")
	}
	if *from == "" {
		log.Fatal("migrate-db needs --from or a DATABASE_URL in the environment")
	}
	if err := database.Migrate(*from, *to, log.Printf); err != nil {
		log.Fatalf("migrate-db failed: %v", err)
	}
	log.Printf("Migration complete. Set DATABASE_URL on the server to the --to value, %s", database.RedactDSN(*to))
}
