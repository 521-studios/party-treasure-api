package main

import (
	"bytes"
	"context"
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
	for _, bad := range [][]string{{"-table", "t"}, {"-sub", "s"}, append(ok, "-games", "12,", "34"), append(ok, "-games", "12,"), append(ok, "-games", "01KSTUB"), append(ok, "true", "-delete")} {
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

func TestRun_ListsWithoutWritingOrLoggingNames(t *testing.T) {
	var out, log bytes.Buffer
	if err := run(context.Background(), store.New(readOnly{}, "t"), readOnly{}, options{table: "t", sub: "s"}, &out, &log); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Private Name") {
		t.Errorf("the list lacks the party: %s", out.String())
	}
	if l := log.String(); strings.Contains(l, "Private Name") || !strings.Contains(l, "linked=1") || !strings.Contains(l, "game 73") {
		t.Errorf("log: %s", l)
	}
}
