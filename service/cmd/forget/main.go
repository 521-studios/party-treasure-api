// Command forget lists everything Party Treasure holds about one person, and
// deletes it only with -delete (oh8o9.3.5; 521-architect delete-my-data.md).
//
//	AWS_PROFILE=521-Staging-Admin AWS_REGION=us-east-2 go run ./cmd/forget -table party-treasure-api-staging -sub <sub> -games 12,34
//	AWS_PROFILE=521-Staging-Admin AWS_REGION=us-east-2 go run ./cmd/forget -table party-treasure-api-staging -sub <sub> -games 12,34 -delete
//
// The list goes to stdout as JSON and is the person's copy, so it leaves out
// other people's ids. It has their characters in other people's parties, but not
// what those characters hold: that's the party's, and stays with it. stderr gets
// ids and counts, never a name.
//
// Run it after Let's Roll's own deletion, and give -games the games that one
// deleted: a linked party goes with its game, and Party Treasure can't tell who
// runs the game now. Without its game in -games, a linked party that names the
// person only loses the name. In production, each -delete needs Devon's yes.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/521studios/party-treasure-api/internal/store"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
)

func main() {
	log.SetFlags(0)
	o, err := parseArgs(os.Args[1:])
	if err != nil {
		log.Fatal(err)
	}
	ctx := context.Background()
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		log.Fatalf("aws config: %v", err)
	}
	db := dynamodb.NewFromConfig(awsCfg)
	if err := run(ctx, store.New(db, o.table), db, o, os.Stdout, os.Stderr); err != nil {
		log.Fatal(err)
	}
}

type options struct {
	table, sub string
	games      []string
	del        bool
}

var gameID = regexp.MustCompile(`^[1-9][0-9]*$`)

func parseArgs(args []string) (options, error) {
	var o options
	var games string
	fs := flag.NewFlagSet("forget", flag.ContinueOnError)
	fs.StringVar(&o.table, "table", "", "DynamoDB table, party-treasure-api-<env>")
	fs.StringVar(&o.sub, "sub", "", "the person's sub")
	fs.StringVar(&games, "games", "", "ids of the games Let's Roll deleted, comma-separated")
	fs.BoolVar(&o.del, "delete", false, "delete (default only lists)")
	if err := fs.Parse(args); err != nil {
		return options{}, err
	}
	if o.table == "" || o.sub == "" {
		return options{}, errors.New("-table and -sub are required")
	}
	if fs.NArg() > 0 { // "-games 12, 34 -delete" would otherwise drop 34 and -delete
		return options{}, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if games != "" {
		o.games = strings.Split(games, ",")
	}
	for _, g := range o.games {
		if !gameID.MatchString(g) {
			return options{}, fmt.Errorf("-games: %q isn't a Let's Roll game id", g)
		}
	}
	return o, nil
}

// kinds counts rows by the first part of their sk; a USER# row's by its pk.
func kinds(rows []store.PersonRow) map[string]int {
	n := map[string]int{}
	for _, r := range rows {
		k, _, _ := strings.Cut(r.SK, "#")
		if strings.HasPrefix(r.PK, "USER#") {
			k = "USER"
		}
		n[k]++
	}
	return n
}

func run(ctx context.Context, st *store.Store, db dynamodb.ScanAPIClient, o options, stdout, stderr io.Writer) error {
	p, err := st.Person(ctx, db, o.sub, o.games)
	if err != nil {
		return err
	}
	fmt.Fprintf(stderr, "sub %s on %s: found parties=%d linked=%d characters=%d user_rows=%d\n",
		p.Sub, o.table, len(p.Parties), len(p.Linked), len(p.Characters), p.UserRows)
	fmt.Fprintf(stderr, "rows: %v\n", kinds(p.Rows))
	matched := map[string]bool{}
	for _, pp := range p.Parties {
		matched[pp.GameID] = true
		if pp.GameID == "" {
			fmt.Fprintf(stderr, "party %s goes: theirs, with no game\n", pp.ID)
		} else {
			fmt.Fprintf(stderr, "party %s goes: game %s is in -games\n", pp.ID, pp.GameID)
		}
	}
	for _, g := range o.games {
		if !matched[g] {
			fmt.Fprintf(stderr, "game %s has no party here: check the id, unless it never had one or this is a rerun\n", g)
		}
	}
	for _, l := range p.Linked {
		fmt.Fprintf(stderr, "party %s stays, without their id: it belongs to game %s. If Let's Roll deleted that game, add it to -games first.\n", l.ID, l.GameID)
	}
	if !o.del {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if p.Rows == nil {
			p.Rows = []store.PersonRow{}
		}
		return enc.Encode(p.Rows)
	}
	if err := st.Forget(ctx, p, o.games, time.Now()); err != nil {
		return fmt.Errorf("stopped part-way; run it again: %w", err)
	}
	_, err = fmt.Fprintf(stderr, "sub %s on %s: deleted\n", p.Sub, o.table)
	return err
}
