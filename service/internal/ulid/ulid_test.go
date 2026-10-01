package ulid

import (
	"strings"
	"testing"
	"time"
)

func TestNew_ShapeAndCharset(t *testing.T) {
	id := New()
	if len(id) != 26 {
		t.Fatalf("len = %d, want 26 (%q)", len(id), id)
	}
	for _, c := range id {
		if !strings.ContainsRune(crockford, c) {
			t.Fatalf("id %q contains non-Crockford char %q", id, c)
		}
	}
}

func TestNew_UniqueAndTimeSortable(t *testing.T) {
	a := New()
	// Advance a millisecond so the timestamp prefix differs, then b > a lexically.
	time.Sleep(2 * time.Millisecond)
	b := New()
	if a == b {
		t.Fatal("two ids collided")
	}
	if !(a < b) {
		t.Fatalf("later id %q should sort after earlier %q", b, a)
	}
}
