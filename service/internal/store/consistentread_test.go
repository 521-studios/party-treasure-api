package store

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// Every read feeds (or may feed) a conditional write, and an eventually
// consistent one can return a stale payload and 409 spuriously (eu3c). Checked
// on the source so call sites the fake never reaches are covered too.
func TestEveryReadIsConsistent(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "store.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	ast.Inspect(f, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		sel, ok := lit.Type.(*ast.SelectorExpr)
		if !ok || (sel.Sel.Name != "GetItemInput" && sel.Sel.Name != "QueryInput") {
			return true
		}
		seen++
		for _, e := range lit.Elts {
			if kv, ok := e.(*ast.KeyValueExpr); ok {
				if id, ok := kv.Key.(*ast.Ident); ok && id.Name == "ConsistentRead" && isBoolTrue(kv.Value) {
					return true
				}
			}
		}
		t.Errorf("%s literal without ConsistentRead: aws.Bool(true)", sel.Sel.Name)
		return true
	})
	if seen < 9 { // 8 GetItem + 1 Query today; guards against the parse finding nothing
		t.Fatalf("found %d read inputs, want >= 9", seen)
	}
}

// isBoolTrue reports whether e is aws.Bool(true).
func isBoolTrue(e ast.Expr) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return false
	}
	fn, ok := call.Fun.(*ast.SelectorExpr)
	arg, ok2 := call.Args[0].(*ast.Ident)
	return ok && ok2 && fn.Sel.Name == "Bool" && arg.Name == "true"
}
