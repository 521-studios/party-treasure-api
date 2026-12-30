package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/521studios/party-treasure-api/internal/store"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

func TestParseArgs(t *testing.T) {
	ok := []string{"-table", "t", "-sub", "s"}
	o, err := parseArgs(append(ok, "-games", "12,34"))
	if err != nil || o.del || len(o.games) != 2 {
		t.Fatalf("%+v, %v: want two games and no delete", o, err)
	}
	if o, err := parseArgs(append(ok, "-delete")); err != nil || !o.del {
		t.Fatalf("%+v, %v: want delete", o, err)
	}
	for _, bad := range [][]string{{"-table", "t"}, {"-sub", "s"}, append(ok, "-games", "12,", "34"), append(ok, "-games", "12,"), append(ok, "-games", "012"), append(ok, "-games", "01KSTUB"), append(ok, "true", "-delete")} {
		if o, err := parseArgs(bad); err == nil {
			t.Errorf("%q gave %+v, want an error", bad, o)
		}
	}
}

// readOnly has one linked party of the person's; any write panics.
type readOnly struct{ store.DynamoAPI }

func (readOnly) Scan(context.Context, *dynamodb.ScanInput, ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error) {
	s := func(v string) types.AttributeValue { return &types.AttributeValueMemberS{Value: v} }
	return &dynamodb.ScanOutput{Items: []map[string]types.AttributeValue{
		{"pk": s("PARTY#P1"), "sk": s("META"), "payload": s(`{"id":"P1","name":"Private Name","gm_sub":"s","lets_roll_game_id":"73"}`)},
	}}, nil
}

func (readOnly) Query(context.Context, *dynamodb.QueryInput, ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	return &dynamodb.QueryOutput{}, nil
}

func TestRun_ListsWithoutWritingOrLoggingNames(t *testing.T) {
	var out, log bytes.Buffer
	if err := run(context.Background(), store.New(readOnly{}, "t"), readOnly{}, options{table: "t", sub: "s", games: []string{"99"}}, &out, &log); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Private Name") {
		t.Errorf("the list lacks the party: %s", out.String())
	}
	if l := log.String(); strings.Contains(l, "Private Name") || !strings.Contains(l, "linked=1") || !strings.Contains(l, "game 73") || !strings.Contains(l, "game 99 has no party here") || !strings.Contains(l, "META:1") {
		t.Errorf("log: %s", l)
	}
}

// failing refuses the first thing a delete does after the list.
type failing struct{ readOnly }

func (failing) GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	return nil, errors.New("down")
}

func TestRun_DeleteThatFailsSaysSo(t *testing.T) {
	var out, log bytes.Buffer
	err := run(context.Background(), store.New(failing{}, "t"), failing{}, options{table: "t", sub: "s", games: []string{"73"}, del: true}, &out, &log)
	if err == nil || strings.Contains(log.String(), "deleted") || out.Len() > 0 {
		t.Fatalf("err %v, log %q, out %q", err, log.String(), out.String())
	}
}
