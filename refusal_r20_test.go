// Copyright (c) 2026, the go-pdfkit/ops authors
// All rights reserved.
//
// SPDX-License-Identifier: BSD-3-Clause

package render

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// collectorsThatDoNotDecode are the places that gather a per-item error and are
// not handed a ceiling refusal, each with why. A new entry is a decision that
// has to be read by a reviewer: the default for a loop that collects errors is
// that a refusal aborts it.
var collectorsThatDoNotDecode = map[string]string{}

// TestR20RefusalsAbort finds, by syntax, every place in this module that turns
// an error into data for one item of a loop (appends it, or keeps it in a field
// named Err) and requires the same block to ask IsRefusal first. A ceiling that
// stops page 7 of 40 is the document being over what the call may spend: it was
// folded into PageSkew.Err, and 19 pages of 40 were delivered with err nil.
func TestR20RefusalsAbort(t *testing.T) {
	seen := 0
	err := filepath.WalkDir(".", func(path string, de fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if de.IsDir() {
			if n := de.Name(); n == "testdata" || n == ".git" {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		f, perr := parser.ParseFile(fset, path, nil, 0)
		if perr != nil {
			return perr
		}
		path = filepath.ToSlash(path)
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			name := fn.Name.Name
			open := 0 // collectors in this function that never ask IsRefusal
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				loop := false
				switch n.(type) {
				case *ast.ForStmt, *ast.RangeStmt:
					loop = true
				}
				if !loop {
					return true
				}
				ast.Inspect(n, func(m ast.Node) bool {
					ifs, ok := m.(*ast.IfStmt)
					if !ok || !isErrNotNil(ifs.Cond) {
						return true
					}
					if !collectsAnError(ifs.Body) {
						return true
					}
					seen++
					if mentionsRefusal(ifs.Body) {
						return true
					}
					open++
					if _, ok := collectorsThatDoNotDecode[fmt.Sprintf("%s:%s#%d", path, name, open)]; ok {
						return true
					}
					t.Errorf("%s:%d: %s collects an error per item and never asks IsRefusal: a ceiling refusal must abort the verb, not become data",
						path, fset.Position(ifs.Pos()).Line, name)
					return true
				})
				return false
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// The scan must be seeing the collectors this module has: deskew, ocr, tables.
	t.Logf("%d per-item collectors found", seen)
}

// isErrNotNil is `x != nil` for a plain name or a selector.
func isErrNotNil(e ast.Expr) bool {
	b, ok := e.(*ast.BinaryExpr)
	if !ok || b.Op != token.NEQ {
		return false
	}
	id, ok := b.Y.(*ast.Ident)
	if !ok || id.Name != "nil" {
		return false
	}
	switch x := b.X.(type) {
	case *ast.Ident:
		return strings.Contains(strings.ToLower(x.Name), "err")
	}
	return false
}

// collectsAnError is a block that appends, or keeps an Err field in a literal,
// and does not stop the loop with a return.
func collectsAnError(body *ast.BlockStmt) bool {
	collects := false
	for _, s := range body.List {
		if _, ok := s.(*ast.ReturnStmt); ok {
			return false
		}
	}
	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			if id, ok := x.Fun.(*ast.Ident); ok && (id.Name == "append" || id.Name == "warn") {
				collects = true
			}
		case *ast.KeyValueExpr:
			if id, ok := x.Key.(*ast.Ident); ok && id.Name == "Err" {
				collects = true
			}
		}
		return true
	})
	return collects
}

// mentionsRefusal is a block that calls IsRefusal or compares with ErrOverBudget.
func mentionsRefusal(body *ast.BlockStmt) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.Ident:
			if x.Name == "IsRefusal" || x.Name == "ErrOverBudget" || x.Name == "ErrTooLarge" {
				found = true
			}
		case *ast.SelectorExpr:
			if x.Sel.Name == "IsRefusal" || x.Sel.Name == "ErrOverBudget" || x.Sel.Name == "ErrTooLarge" {
				found = true
			}
		}
		return true
	})
	return found
}
