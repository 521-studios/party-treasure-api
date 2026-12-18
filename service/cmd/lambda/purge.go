package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/521studios/party-treasure-api/internal/store"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
)

// purgeStore is the purge's view of the store.
type purgeStore interface {
	DuePurges(context.Context, time.Time) ([]store.PurgeDue, error)
	PurgeParty(context.Context, store.PurgeDue, time.Time) (store.PurgeCounts, error)
}

// runPurge erases every deleted party that's due (5c66), logging one line per
// party: its id and row counts, never a sub. It stops early, without error, when
// ctx is nearly out: the next run carries on from the queue.
func runPurge(ctx context.Context, st purgeStore, now time.Time) error {
	due, err := st.DuePurges(ctx, now)
	if err != nil {
		return fmt.Errorf("purge: list due: %w", err)
	}
	for i, d := range due {
		if dl, ok := ctx.Deadline(); ok && time.Until(dl) < 10*time.Second {
			slog.Warn("purge: out of time; the next run continues", "left", len(due)-i)
			return nil
		}
		n, err := st.PurgeParty(ctx, d, now)
		if err != nil {
			return fmt.Errorf("purge: party %s: %w", d.PartyID, err)
		}
		slog.Info("purged party", "party", d.PartyID, "rows", map[string]int(n))
	}
	return nil
}

// purgeMain is the scheduled purge Lambda: the same binary as the API, run with
// PURGE_JOB=1 as its own function, which only the schedule can invoke.
func purgeMain(start func(any)) {
	table := os.Getenv("PARTY_TABLE")
	if table == "" {
		slog.Error("startup: PARTY_TABLE is required")
		os.Exit(1)
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(context.Background())
	if err != nil {
		slog.Error("startup: aws config", "err", err)
		os.Exit(1)
	}
	st := store.New(dynamodb.NewFromConfig(awsCfg), table)
	start(func(ctx context.Context) error { return runPurge(ctx, st, time.Now()) })
}
