package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// row is one stored item, or why it couldn't be read.
type row struct {
	partyID, itemID string
	item            model.Item
	err             error
}

// scanItems reads every party's items, deleted parties' too: those can be restored.
func scanItems(ctx context.Context, db dynamodb.ScanAPIClient, table string) ([]row, error) {
	pages := dynamodb.NewScanPaginator(db, &dynamodb.ScanInput{
		TableName:        aws.String(table),
		FilterExpression: aws.String("begins_with(pk, :pk) AND begins_with(sk, :sk)"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":pk": &types.AttributeValueMemberS{Value: "PARTY#"},
			":sk": &types.AttributeValueMemberS{Value: "ITEM#"},
		},
	})
	var rows []row
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, it := range page.Items {
			r := row{partyID: strings.TrimPrefix(str(it["pk"]), "PARTY#"), itemID: strings.TrimPrefix(str(it["sk"]), "ITEM#")}
			if err := json.Unmarshal([]byte(str(it["payload"])), &r.item); err != nil {
				r.err = fmt.Errorf("unreadable payload: %w", err)
			}
			rows = append(rows, r)
		}
	}
	return rows, nil
}

// str is a string attribute's value, or "" when it's missing or another type.
func str(av types.AttributeValue) string {
	if s, ok := av.(*types.AttributeValueMemberS); ok {
		return s.Value
	}
	return ""
}

type candidate struct {
	EntryID string `json:"entry_id"`
	Type    string `json:"type"`
	Name    string `json:"name"`
}

// answer is what /resolve says about one game_id. With no entry id, no candidates
// and not gone, nothing matched.
type answer struct {
	GameID     string      `json:"game_id"`
	EntryID    string      `json:"entry_id"`
	Candidates []candidate `json:"candidates"`
	Gone       bool        `json:"gone"`
}

const maxResolveRefs = 500 // the endpoint's limit per call

// resolver asks pfsrd2-data-api's POST /resolve which entry each game_id names.
type resolver struct {
	url  string
	http *http.Client
}

func (r *resolver) resolve(ctx context.Context, gameIDs []string) (map[string]answer, error) {
	out := make(map[string]answer, len(gameIDs))
	for len(gameIDs) > 0 {
		n := min(len(gameIDs), maxResolveRefs)
		answers, err := r.call(ctx, gameIDs[:n])
		if err != nil {
			return nil, err
		}
		if len(answers) != n {
			return nil, fmt.Errorf("%d answers for %d refs", len(answers), n)
		}
		for i, a := range answers {
			if a.GameID != gameIDs[i] {
				return nil, fmt.Errorf("answer %d is for %q, not %q", i, a.GameID, gameIDs[i])
			}
			out[a.GameID] = a
		}
		gameIDs = gameIDs[n:]
	}
	return out, nil
}

func (r *resolver) call(ctx context.Context, gameIDs []string) ([]answer, error) {
	type ref struct {
		GameID string `json:"game_id"`
	}
	refs := make([]ref, len(gameIDs))
	for i, id := range gameIDs {
		refs[i].GameID = id
	}
	body, err := json.Marshal(map[string]any{"refs": refs})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-amz-content-sha256", hex.EncodeToString(sum[:])) // CloudFront answers 403 without it
	resp, err := r.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return nil, fmt.Errorf("%s: %s", resp.Status, msg)
	}
	var answers []answer
	if err := json.NewDecoder(resp.Body).Decode(&answers); err != nil {
		return nil, fmt.Errorf("decode answers: %w", err)
	}
	return answers, nil
}
