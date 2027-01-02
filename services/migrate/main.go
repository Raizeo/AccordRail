package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/Raizeo/AccordRail/internal/platform/config"
	"github.com/Raizeo/AccordRail/internal/platform/database"
	"github.com/Raizeo/AccordRail/migrations"
)

const usage = "usage: go run ./services/migrate [up|down|status [--json]|verify [--require-latest]|backfill-checksums]"

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("%s", usage)
	}
	cmd := args[0]
	var jsonOutput bool
	var requireLatest bool

	switch cmd {
	case "up", "down", "backfill-checksums":
		if len(args) != 1 {
			return fmt.Errorf("%s", usage)
		}
	case "status":
		if len(args) == 2 && args[1] == "--json" {
			jsonOutput = true
		} else if len(args) != 1 {
			return fmt.Errorf("%s", usage)
		}
	case "verify":
		if len(args) == 2 && args[1] == "--require-latest" {
			requireLatest = true
		} else if len(args) != 1 {
			return fmt.Errorf("%s", usage)
		}
	default:
		return fmt.Errorf("%s", usage)
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	pool, err := database.OpenWithOptions(ctx, cfg.DatabaseURL, cfg.DatabaseOptions())
	if err != nil {
		return err
	}
	defer pool.Close()

	switch cmd {
	case "up":
		return migrations.Up(ctx, pool)
	case "down":
		return migrations.Down(ctx, pool)
	case "status":
		records, err := migrations.Status(ctx, pool)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeStatusJSON(out, records)
		}
		return writeStatusTable(out, records)
	case "verify":
		records, err := migrations.Verify(ctx, pool, requireLatest)
		if len(records) > 0 {
			if writeErr := writeStatusTable(out, records); writeErr != nil && err == nil {
				return writeErr
			}
		}
		return err
	case "backfill-checksums":
		updated, err := migrations.BackfillChecksums(ctx, pool)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "Backfilled checksums for %d migration(s).\n", updated)
		return err
	default:
		return fmt.Errorf("%s", usage)
	}
}

func writeStatusJSON(out io.Writer, records []migrations.MigrationRecord) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(records)
}

func writeStatusTable(out io.Writer, records []migrations.MigrationRecord) error {
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, "VERSION\tSTATE\tAPPLIED_AT\tCHECKSUM"); err != nil {
		return err
	}
	for _, r := range records {
		appliedAt := "-"
		if r.AppliedAt != nil {
			appliedAt = r.AppliedAt.UTC().Format(time.RFC3339)
		}
		checksum := r.RecordedChecksum
		if checksum == "" {
			checksum = r.ExpectedChecksum
		}
		if checksum == "" {
			checksum = "-"
		} else if len(checksum) > 12 {
			checksum = checksum[:12]
		}
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", r.Version, r.State, appliedAt, checksum); err != nil {
			return err
		}
	}
	return tw.Flush()
}
