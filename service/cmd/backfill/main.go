// Command backfill puts the entry_id beside every pfsrd2 game_id in the stored
// items' refs (quck.6.2): the ref, its base, and the ids inside modifications.
// Trades and the ledger name items by id and hold no refs. It is a dry run,
// which only reads, unless -write is given.
//
//	AWS_PROFILE=521-Staging-Admin AWS_REGION=us-east-2 go run ./cmd/backfill -env staging          # dry run
//	AWS_PROFILE=521-Staging-Admin AWS_REGION=us-east-2 go run ./cmd/backfill -env staging -write
//
// An id that doesn't resolve to exactly one entry is listed and left alone, never
// guessed. It is safe to run again: ids that already have an entry id are skipped.
// Before the first -write in an environment: Encounter Builder's backfill is done
// there, Devon has approved it, and the table has an on-demand backup.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/521studios/party-treasure-api/internal/store"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
)

// resolveURLs pairs each environment's table with its own index, so a run can't mix them.
var resolveURLs = map[string]string{
	"staging":    "https://party-treasure.staging.521studios.com/api/pfsrd2/resolve",
	"production": "https://party-treasure.521studios.com/api/pfsrd2/resolve",
}

func main() {
	env, write, err := parseArgs(os.Args[1:])
	if err != nil {
		log.Fatal(err)
	}
	ctx := context.Background()
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		log.Fatalf("aws config: %v", err)
	}
	table := "party-treasure-api-" + env
	db := dynamodb.NewFromConfig(awsCfg)
	res := &resolver{url: resolveURLs[env], http: &http.Client{Timeout: 30 * time.Second}}

	mode := "DRY RUN"
	if write {
		mode = "WRITE"
	}
	fmt.Printf("%s on %s\n", mode, table)
	rows, err := scanItems(ctx, db, table)
	if err != nil {
		log.Fatalf("scan: %v", err)
	}
	if err := run(ctx, os.Stdout, rows, res.resolve, store.New(db, table), write); err != nil {
		log.Fatal(err)
	}
}

func parseArgs(args []string) (env string, write bool, err error) {
	fs := flag.NewFlagSet("backfill", flag.ContinueOnError)
	fs.StringVar(&env, "env", "", "staging or production")
	fs.BoolVar(&write, "write", false, "write (default is a dry run)")
	if err := fs.Parse(args); err != nil {
		return "", false, err
	}
	if resolveURLs[env] == "" {
		return "", false, errors.New("-env must be staging or production")
	}
	return env, write, nil
}

// itemStore is the one write the backfill makes: UpdateItem writes only if the
// row is still the one it read, so an edit made meanwhile is never overwritten.
type itemStore interface {
	UpdateItem(ctx context.Context, partyID, itemID string, apply func(model.Item) (model.Item, error)) (model.Item, error)
}

type resolveFunc func(ctx context.Context, gameIDs []string) (map[string]answer, error)

// tally is what a run found and did, for the summary.
type tally struct {
	had, fillable, written, changed, deleted, failed int
	left                                             map[string]int // ids left alone, by reason
}

// run reports on every row and, with write, fills the ids that resolve to one entry.
func run(ctx context.Context, out io.Writer, rows []row, resolve resolveFunc, st itemStore, write bool) error {
	ids := unresolvedIDs(rows)
	answers, err := resolve(ctx, ids)
	if err != nil {
		return fmt.Errorf("resolve: %w", err)
	}
	t := tally{left: map[string]int{}}
	for _, r := range rows {
		fillable, err := t.report(out, r, answers)
		if err == nil && write && fillable {
			var n int
			n, err = writeRow(ctx, st, r, answers)
			t.written += n
		}
		t.count(out, r, err)
	}
	fmt.Fprintf(out, "%d items, %d distinct game_ids to resolve\n", len(rows), len(ids))
	fmt.Fprintf(out, "ids: %d already done, %d resolve to one entry, %d written\n", t.had, t.fillable, t.written)
	fmt.Fprintf(out, "left alone: %d ambiguous, %d gone, %d no match\n", t.left[ambiguous], t.left[entryGone], t.left[noMatch])
	fmt.Fprintf(out, "items: %d changed while saving, %d deleted since the scan, %d failed\n", t.changed, t.deleted, t.failed)
	if t.failed+t.changed > 0 {
		return fmt.Errorf("%d items failed and %d changed while saving; run again", t.failed, t.changed)
	}
	return nil
}

// unresolvedIDs lists each game_id that lacks an entry id once. A row that can't
// be read is skipped here; report returns its error.
func unresolvedIDs(rows []row) []string {
	var ids []string
	seen := map[string]bool{}
	for _, r := range rows {
		_, res, _ := fillRef(r.item.Ref, nil) // with no answers, every id is unresolved
		for _, u := range res.unresolved {
			if !seen[u.gameID] {
				seen[u.gameID] = true
				ids = append(ids, u.gameID)
			}
		}
	}
	return ids
}

// report counts one row's ids, lists those left alone, and says if any can be filled.
func (t *tally) report(out io.Writer, r row, answers map[string]answer) (fillable bool, err error) {
	if r.err != nil {
		return false, r.err
	}
	_, res, err := fillRef(r.item.Ref, answers)
	if err != nil {
		return false, err
	}
	t.had += res.had
	t.fillable += res.filled
	for _, u := range res.unresolved {
		t.left[u.reason]++
		fmt.Fprintf(out, "LEFT party %s item %s %q %s %s: %s", r.partyID, r.itemID, r.item.Name, u.path, u.gameID, u.reason)
		for _, c := range u.candidates {
			fmt.Fprintf(out, "; %s %q %s", c.Type, c.Name, c.EntryID)
		}
		fmt.Fprintln(out)
	}
	return res.filled > 0, nil
}

// writeRow fills the row as it is stored now, not as it was scanned, and returns
// how many ids it filled.
func writeRow(ctx context.Context, st itemStore, r row, answers map[string]answer) (int, error) {
	filled := 0
	_, err := st.UpdateItem(ctx, r.partyID, r.itemID, func(it model.Item) (model.Item, error) {
		ref, res, err := fillRef(it.Ref, answers)
		it.Ref, filled = ref, res.filled
		return it, err
	})
	if err != nil {
		return 0, err
	}
	return filled, nil
}

// count records how one row ended. A row deleted since the scan needs nothing more.
func (t *tally) count(out io.Writer, r row, err error) {
	switch {
	case err == nil:
	case errors.Is(err, store.ErrNotFound):
		t.deleted++
	case errors.Is(err, store.ErrConflict):
		t.changed++
		fmt.Fprintf(out, "CHANGED party %s item %s: edited while saving; run again\n", r.partyID, r.itemID)
	default:
		t.failed++
		fmt.Fprintf(out, "FAILED party %s item %s: %v\n", r.partyID, r.itemID, err)
	}
}
