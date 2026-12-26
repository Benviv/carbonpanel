// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// Every StartServer/RestartServer handler must defer publication.Resolve so
// committed staged changes are either acknowledged, retained, or compensated
// on every return path.
func TestLifecycleSuccessResponsesFinishNextRestartUndo(t *testing.T) {
	fset := token.NewFileSet()
	source, err := parser.ParseFile(fset, "server.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"StartServer", "RestartServer"} {
		fn := findServiceFunc(source, name)
		if fn == nil {
			t.Fatalf("%s: handler not found; the check is stale", name)
		}
		hasResolveDefer := false
		ast.Inspect(fn.Body, func(node ast.Node) bool {
			deferStmt, ok := node.(*ast.DeferStmt)
			if !ok {
				return true
			}
			lit, ok := deferStmt.Call.Fun.(*ast.FuncLit)
			if !ok {
				return true
			}
			ast.Inspect(lit.Body, func(inner ast.Node) bool {
				call, ok := inner.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "Resolve" {
					return true
				}
				ident, ok := sel.X.(*ast.Ident)
				if ok && ident.Name == "publication" {
					hasResolveDefer = true
				}
				return true
			})
			return true
		})
		if !hasResolveDefer {
			t.Errorf("%s: must defer publication.Resolve(...)", name)
		}
	}
}

func findServiceFunc(source *ast.File, name string) *ast.FuncDecl {
	for _, decl := range source.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Recv != nil && fn.Name.Name == name {
			return fn
		}
	}
	return nil
}
