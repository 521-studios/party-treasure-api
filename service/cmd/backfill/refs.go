package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/521studios/party-treasure-api/internal/model"
)

const (
	ambiguous = "ambiguous"
	entryGone = "the entry is gone"
	noMatch   = "no match"
)

// itemTypes are the entry types a treasure line can hold (Add treasure's list).
var itemTypes = []string{"equipment", "weapons", "armor", "shields"}

// effectTypes are the entry types an item effect can name: a rune or material is
// an item, and a scroll's or wand's effect is its spell.
var effectTypes = append([]string{"spells"}, itemTypes...)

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
	if len(fit) == 2 {
		a, b := fit[0], fit[1]
		if a.Type == "equipment" {
			a, b = b, a
		}
		if a.Type == "weapons" && b.Type == "equipment" {
			return a.EntryID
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
		mod, err := r.fillRawMod(raw, p, answers)
		if err != nil {
			return ref, fmt.Errorf("%s: %w", p, err)
		}
		mods[i] = mod
	}
	ref.Modifications = mods
	return ref, nil
}

// fillRawMod fills one modification. With nothing to fill it returns raw itself.
func (r *result) fillRawMod(raw json.RawMessage, path string, answers map[string]answer) (json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber() // keep numbers exactly as stored
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	before := r.filled
	r.fillMod(v, path, "", answers)
	if r.filled == before {
		return raw, nil
	}
	return json.Marshal(v)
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
		r.fillObject(v, path, kind, answers)
	}
}

func (r *result) fillObject(obj map[string]any, path, kind string, answers map[string]answer) {
	if k, ok := obj["kind"].(string); ok {
		kind = k
	}
	for _, k := range slices.Sorted(maps.Keys(obj)) { // sorted: the same report every run
		if k == "json" {
			continue
		}
		if s, ok := obj[k].(string); ok {
			r.fillID(obj, k, s, path+"."+k, kind, answers)
		} else {
			r.fillMod(obj[k], path+"."+k, kind, answers)
		}
	}
}

// fillID puts the entry id beside obj[key] when key names a game_id.
func (r *result) fillID(obj map[string]any, key, gameID, path, kind string, answers map[string]answer) {
	prefix, ok := strings.CutSuffix(key, "game_id")
	if !ok || gameID == "" || (prefix != "" && !strings.HasSuffix(prefix, "_")) {
		return
	}
	entryKey := prefix + "entry_id"
	if id, _ := obj[entryKey].(string); id != "" {
		r.had++
		return
	}
	if id := r.pick(path, gameID, modTypes(prefix, kind), answers); id != "" {
		obj[entryKey] = id
	}
}

// modTypes is the entry types a modification's id can name. An id whose place
// doesn't say is only filled when one entry has it.
func modTypes(prefix, kind string) []string {
	if prefix == "effect_" || (prefix == "" && kind == "item_effect") {
		return effectTypes
	}
	return nil
}
