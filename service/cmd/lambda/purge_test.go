package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/521studios/party-treasure-api/internal/store"
)

type fakePurge struct {
	due    []store.PurgeDue
	dueErr error
	failOn string
	done   []string
}

func (f *fakePurge) DuePurges(context.Context, time.Time) ([]store.PurgeDue, error) {
	return f.due, f.dueErr
}

func (f *fakePurge) PurgeParty(_ context.Context, d store.PurgeDue, _ time.Time) (store.PurgeCounts, error) {
	if d.PartyID == f.failOn {
		return nil, errors.New("boom")
	}
	f.done = append(f.done, d.PartyID)
	return store.PurgeCounts{"ITEM": 2, "USER": 1}, nil
}

func TestRunPurge(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	due := []store.PurgeDue{{PartyID: "A"}, {PartyID: "B"}}

	f := &fakePurge{due: due}
	if err := runPurge(context.Background(), f, time.Now()); err != nil || strings.Join(f.done, ",") != "A,B" {
		t.Fatalf("purged %v, err %v", f.done, err)
	}
	if got := strings.Count(logs.String(), "purged party"); got != 2 || !strings.Contains(logs.String(), "party=A") || !strings.Contains(logs.String(), "ITEM:2") {
		t.Fatalf("want one line per party with id and counts; got:\n%s", logs.String())
	}

	if err := runPurge(context.Background(), &fakePurge{dueErr: errors.New("down")}, time.Now()); err == nil {
		t.Fatal("a failed queue read must fail the run")
	}
	f = &fakePurge{due: due, failOn: "A"}
	if err := runPurge(context.Background(), f, time.Now()); err == nil || strings.Join(f.done, ",") != "B" {
		t.Fatalf("a failed party must not hold up the rest, and must fail the run: err %v, done %v", err, f.done)
	}

	// Nearly out of time: stop cleanly and leave the rest for the next run.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	f = &fakePurge{due: due}
	if err := runPurge(ctx, f, time.Now()); err != nil || len(f.done) != 0 {
		t.Fatalf("out of time: err %v, done %v", err, f.done)
	}
}
