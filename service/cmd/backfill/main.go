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
	env := flag.String("env", "", "staging or production")
	write := flag.Bool("write", false, "write (default is a dry run)")
	flag.Parse()
	url, ok := resolveURLs[*env]
	if !ok {
		log.Fatal("-env must be staging or production")
	}
	ctx := context.Background()
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		log.Fatalf("aws config: %v", err)
	}
	table := "party-treasure-api-" + *env
	db := dynamodb.NewFromConfig(awsCfg)
	res := &resolver{url: url, http: &http.Client{Timeout: 30 * time.Second}}

	mode := "DRY RUN"
	if *write {
		mode = "WRITE"
	}
	fmt.Printf("%s on %s\n", mode, table)
	rows, err := scanItems(ctx, db, table)
	if err != nil {
		log.Fatalf("scan: %v", err)
	}
	if err := run(ctx, os.Stdout, rows, res.resolve, store.New(db, table), *write); err != nil {
		log.Fatal(err)
	}
}

// itemStore is the one write the backfill makes: UpdateItem writes only if the
// row is still the one it read, so an edit made meanwhile is never overwritten.
type itemStore interface {
	UpdateItem(ctx context.Context, partyID, itemID string, apply func(model.Item) (model.Item, error)) (model.Item, error)
}

type resolveFunc func(ctx context.Context, gameIDs []string) (map[string]answer, error)

// run reports on every row and, with write, fills the ids that resolve to one entry.
func run(ctx context.Context, out io.Writer, rows []row, resolve resolveFunc, st itemStore, write bool) error {
	var ids []string
	seen := map[string]bool{}
	failed := 0
	for _, r := range rows {
		if r.err != nil {
			continue // reported below
		}
		// With no answers yet every id is unresolved, which lists them all.
		_, res, err := fillRef(r.item.Ref, nil)
		if err != nil {
			continue // reported below
		}
		for _, u := range res.unresolved {
			if !seen[u.gameID] {
				seen[u.gameID] = true
				ids = append(ids, u.gameID)
			}
		}
	}
	answers, err := resolve(ctx, ids)
	if err != nil {
		return fmt.Errorf("resolve: %w", err)
	}

	var had, fillable, filled, changed, gone int
	reasons := map[string]int{}
	for _, r := range rows {
		var res result
		err := r.err
		if err == nil {
			_, res, err = fillRef(r.item.Ref, answers)
		}
		if err != nil {
			failed++
			fmt.Fprintf(out, "FAILED party %s item %s: %v\n", r.partyID, r.itemID, err)
			continue
		}
		had += res.had
		fillable += res.filled
		for _, u := range res.unresolved {
			reasons[u.reason]++
			fmt.Fprintf(out, "LEFT party %s item %s %q %s %s: %s", r.partyID, r.itemID, r.item.Name, u.path, u.gameID, u.reason)
			for _, c := range u.candidates {
				fmt.Fprintf(out, "; %s %q %s", c.Type, c.Name, c.EntryID)
			}
			fmt.Fprintln(out)
		}
		if !write || res.filled == 0 {
			continue
		}
		wrote := 0
		_, err = st.UpdateItem(ctx, r.partyID, r.itemID, func(it model.Item) (model.Item, error) {
			ref, now, err := fillRef(it.Ref, answers)
			it.Ref, wrote = ref, now.filled
			return it, err
		})
		switch {
		case errors.Is(err, store.ErrConflict):
			changed++
			fmt.Fprintf(out, "CHANGED party %s item %s: edited while saving; run again\n", r.partyID, r.itemID)
		case errors.Is(err, store.ErrNotFound):
			gone++ // deleted since the scan: nothing left to fill
		case err != nil:
			failed++
			fmt.Fprintf(out, "FAILED party %s item %s: %v\n", r.partyID, r.itemID, err)
		default:
			filled += wrote
		}
	}

	fmt.Fprintf(out, "%d items, %d distinct game_ids to resolve\n", len(rows), len(ids))
	fmt.Fprintf(out, "ids: %d already done, %d resolve to one entry, %d written\n", had, fillable, filled)
	fmt.Fprintf(out, "left alone: %d ambiguous, %d gone, %d no match\n", reasons[ambiguous], reasons[entryGone], reasons[noMatch])
	fmt.Fprintf(out, "items: %d changed while saving, %d deleted since the scan, %d failed\n", changed, gone, failed)
	if failed+changed > 0 {
		return fmt.Errorf("%d items failed and %d changed while saving; run again", failed, changed)
	}
	return nil
}
