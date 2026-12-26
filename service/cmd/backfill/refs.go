package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/521studios/party-treasure-api/internal/model"
)

// Why an id was left alone.
const (
	ambiguous = "ambiguous"
	entryGone = "the entry is gone"
	noMatch   = "no match"
)

// itemTypes are the entry types a treasure line can hold (Add treasure's list).
var itemTypes = []string{"equipment", "weapons", "armor", "shields"}

// unresolved is a game_id left without an entry id, and where it is in the ref.
type unresolved struct {
	path, gameID, reason string
	candidates           []candidate
}

// result counts one ref's ids. filled is how many this pass gave an entry id.
type result struct {
	had, filled int
	unresolved  []unresolved
}

// pick returns the entry id for gameID, or "" after recording why there is none.
// types are what the id's place in the ref allows; nil means the place doesn't say.
func (r *result) pick(path, gameID string, types []string, answers map[string]answer) string {
	a := answers[gameID]
	id := a.EntryID
	if id == "" {
		id = choose(a.Candidates, types)
	}
	if id != "" {
		r.filled++
		return id
	}
	u := unresolved{path: path, gameID: gameID, reason: noMatch, candidates: a.Candidates}
	if a.Gone {
		u.reason = entryGone
	} else if len(a.Candidates) > 0 {
		u.reason = ambiguous
	}
	r.unresolved = append(r.unresolved, u)
	return ""
}

// choose returns the one candidate that types allows, or "". Of an equipment and
// a weapon it takes the weapon, the record the API has always served for that id.
func choose(cands []candidate, types []string) string {
	var fit []candidate
	for _, c := range cands {
		if slices.Contains(types, c.Type) {
			fit = append(fit, c)
		}
	}
	if len(fit) == 2 && fit[0].Type != fit[1].Type {
		for i, c := range fit {
			if c.Type == "weapons" && fit[1-i].Type == "equipment" {
				return c.EntryID
			}
		}
	}
	if len(fit) == 1 {
		return fit[0].EntryID
	}
	return ""
}

// fillRef returns ref with each missing entry id that answers settle. It changes
// neither its input nor any json snapshot.
func fillRef(ref model.ContentRef, answers map[string]answer) (model.ContentRef, result, error) {
	var res result
	out, err := res.fillRef(ref, "ref", answers)
	return out, res, err
}

func (r *result) fillRef(ref model.ContentRef, path string, answers map[string]answer) (model.ContentRef, error) {
	if ref.EntryID != "" {
		r.had++
	} else if ref.GameID != "" {
		ref.EntryID = r.pick(path+".game_id", ref.GameID, itemTypes, answers)
	}
	if ref.Base != nil {
		base, err := r.fillRef(*ref.Base, path+".base", answers)
		if err != nil {
			return ref, err
		}
		ref.Base = &base
	}
	mods := slices.Clone(ref.Modifications)
	for i, raw := range mods {
		p := path + ".modifications[" + strconv.Itoa(i) + "]"
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber() // keep numbers exactly as stored
		var v any
		if err := dec.Decode(&v); err != nil {
			return ref, fmt.Errorf("%s: %w", p, err)
		}
		before := r.filled
		r.fillMod(v, p, "", answers)
		if r.filled == before {
			continue
		}
		b, err := json.Marshal(v)
		if err != nil {
			return ref, fmt.Errorf("%s: %w", p, err)
		}
		mods[i] = b
	}
	ref.Modifications = mods
	return ref, nil
}

// fillMod fills v, part of a modification, in place: at any depth outside a json
// snapshot, entry_id goes beside game_id and <x>_entry_id beside <x>_game_id.
func (r *result) fillMod(v any, path, kind string, answers map[string]answer) {
	switch v := v.(type) {
	case []any:
		for i, e := range v {
			r.fillMod(e, path+"["+strconv.Itoa(i)+"]", kind, answers)
		}
	case map[string]any:
		if k, ok := v["kind"].(string); ok {
			kind = k
		}
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys) // same report every run
		for _, k := range keys {
			if k == "json" {
				continue
			}
			gameID, isString := v[k].(string)
			if !isString {
				r.fillMod(v[k], path+"."+k, kind, answers)
				continue
			}
			prefix, isID := strings.CutSuffix(k, "game_id")
			if !isID || gameID == "" || (prefix != "" && !strings.HasSuffix(prefix, "_")) {
				continue
			}
			entryKey := prefix + "entry_id"
			if id, _ := v[entryKey].(string); id != "" {
				r.had++
			} else if id := r.pick(path+"."+k, gameID, modTypes(prefix, kind), answers); id != "" {
				v[entryKey] = id
			}
		}
	}
}

// modTypes is the entry types a modification's id can name: runes and other item
// effects are items. Any other id is only filled when one entry has it.
func modTypes(prefix, kind string) []string {
	if prefix == "effect_" || (prefix == "" && kind == "item_effect") {
		return itemTypes
	}
	return nil
}
