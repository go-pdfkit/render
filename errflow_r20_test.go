package render

import (
	"fmt"
	"go/ast"
	"go/build"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
)

// This is the gate on a lesson that came back five times: a refusal of the
// reader (an over-budget decode, a ceiling) folded into per-item data reads as
// "there was nothing there", and the verb that read it succeeds. This test is
// a TRIPWIRE for the shapes below, NOT a proof that no refusal is dropped:
// reviewers bypassed it with 10 shapes (listed at the end of this comment). It
// refuses a watched call whose error does not reach the package's refusal
// helper or a return of its function.
//
// It is TYPE-based, not lexical: the callee of every call is resolved with
// go/types (importing the dependencies from source, so their result types are
// real), then the use of its error is classified:
//
//   - flows: the error variable is an argument of a sink call (the package's
//     helper) or is mentioned by a return of the enclosing function, or the call
//     is itself returned, or is the argument of a sink call;
//   - REFUSED: a `_` discard, a store into a field or index, a dropped result,
//     a variable that is only compared (`if err != nil { continue }`, a bare
//     return), a call whose result is only compared, and a watched function
//     used as a value rather than called.
//
// A call returning reader.Decoded must mention `.Cause` in its function: that
// arm is LEXICAL and weaker (it does not follow Cause to a sink).
//
// Shapes the reviewer confirmed this gate refuses: a bytes.Buffer round-trip of
// the error, fmt.Sprint(any(err)), a method value, a method expression, and a
// field store through a local.
//
// What it does NOT hold (measured bypasses, none of them refused here):
//  1. a package helper returns the error and its caller discards it;
//  2. the error is returned inside a struct whose field is then dropped;
//  3. `return err == nil`, which folds the error into a bool;
//  4. a closure's result is dropped;
//  5. a reader accessor with no error result, which hides the refusal;
//  6. the call goes through an interface method;
//  7. the variable holding the error is overwritten before it is checked;
//  8. a sink is recognised by name only;
//  9. `.Cause` or an unwrap of an unrelated error satisfies the Decoded arm;
//  10. pdffont.Read or a scanner whose Err() is never asked.
//
// The fleet budgetgate `folded-refusal` rule (interprocedural, fail closed)
// will replace this test. The same checker is copied into extract and pdffont
// (their sinks and watched packages differ).

const (
	errflowReader = "github.com/go-pdfkit/reader"
)

var (
	errflowWatched = []string{errflowReader, "github.com/go-pdfkit/pdffont"}
	errflowSinks   = []string{"latch"}
)

var errflowImporter struct {
	once sync.Once
	fset *token.FileSet
	imp  types.Importer
}

// needGoTool skips where the source importer cannot run: it asks `go list`
// for every import, and the BSD lanes run a prebuilt test binary in a VM that
// has no toolchain at the path it was built against. Every other lane runs
// the gate.
func needGoTool(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(runtime.GOROOT(), "bin", "go")); err != nil {
		t.Skipf("no go tool at GOROOT (%v): the gate runs on the lanes that have one", err)
	}
}

// errflowImp is one source importer for the whole test binary: type-checking
// the reader from source takes seconds and its result is cached.
func errflowImp() (*token.FileSet, types.Importer) {
	errflowImporter.once.Do(func() {
		errflowImporter.fset = token.NewFileSet()
		errflowImporter.imp = importer.ForCompiler(errflowImporter.fset, "source", nil)
	})
	return errflowImporter.fset, errflowImporter.imp
}

// errflowCheck type-checks the parsed files as one package and returns what
// breaks the rule (one line each), how many calls it checked, and the type
// errors (which make the answer worthless).
func errflowCheck(fset *token.FileSet, imp types.Importer, files []*ast.File, watched, sinks []string) (violations []string, checked int, typeErrs []error) {
	info := &types.Info{
		Uses:       map[*ast.Ident]types.Object{},
		Defs:       map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
		Types:      map[ast.Expr]types.TypeAndValue{},
	}
	conf := types.Config{Importer: imp, Error: func(err error) { typeErrs = append(typeErrs, err) }}
	conf.Check("p", fset, files, info)

	isWatched := func(pkg *types.Package) bool {
		if pkg == nil {
			return false
		}
		for _, w := range watched {
			if pkg.Path() == w {
				return true
			}
		}
		return false
	}
	isSink := func(name string) bool {
		for _, s := range sinks {
			if s == name {
				return true
			}
		}
		return false
	}
	bad := func(n ast.Node, format string, a ...any) {
		violations = append(violations, fset.Position(n.Pos()).String()+": "+fmt.Sprintf(format, a...))
	}
	errorType := types.Universe.Lookup("error").Type()
	hasErr := func(sig *types.Signature) bool {
		r := sig.Results()
		return r.Len() > 0 && types.Identical(r.At(r.Len()-1).Type(), errorType)
	}
	calleeFunc := func(call *ast.CallExpr) *types.Func {
		var id *ast.Ident
		switch fn := ast.Unparen(call.Fun).(type) {
		case *ast.Ident:
			id = fn
		case *ast.SelectorExpr:
			id = fn.Sel
		}
		if id == nil {
			return nil
		}
		f, _ := info.Uses[id].(*types.Func)
		return f
	}
	calleeName := func(call *ast.CallExpr) string {
		switch fn := ast.Unparen(call.Fun).(type) {
		case *ast.Ident:
			return fn.Name
		case *ast.SelectorExpr:
			return fn.Sel.Name
		}
		return ""
	}
	mentions := func(e ast.Node, v types.Object) bool {
		found := false
		ast.Inspect(e, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && info.Uses[id] == v {
				found = true
			}
			return !found
		})
		return found
	}
	// flows reports whether v reaches a sink call or a return inside body.
	flows := func(body ast.Node, v types.Object) bool {
		ok := false
		ast.Inspect(body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				if isSink(calleeName(n)) {
					for _, a := range n.Args {
						if mentions(a, v) {
							ok = true
						}
					}
				}
			case *ast.ReturnStmt:
				for _, r := range n.Results {
					if mentions(r, v) {
						ok = true
					}
				}
			}
			return !ok
		})
		return ok
	}
	mentionsCause := func(body ast.Node) bool {
		found := false
		ast.Inspect(body, func(n ast.Node) bool {
			if s, ok := n.(*ast.SelectorExpr); ok && s.Sel.Name == "Cause" {
				found = true
			}
			return !found
		})
		return found
	}

	// The identifiers that are the function of a call: a watched function seen
	// anywhere else is used as a value.
	called := map[*ast.Ident]bool{}
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok {
				switch fn := ast.Unparen(c.Fun).(type) {
				case *ast.Ident:
					called[fn] = true
				case *ast.SelectorExpr:
					called[fn.Sel] = true
				}
			}
			return true
		})
	}

	for _, file := range files {
		var stack []ast.Node
		ast.Inspect(file, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			stack = append(stack, n)

			if id, ok := n.(*ast.Ident); ok {
				if fn, ok := info.Uses[id].(*types.Func); ok && isWatched(fn.Pkg()) && hasErr(fn.Type().(*types.Signature)) && !called[id] {
					bad(id, "%s.%s has an error result and is used as a value, not called", fn.Pkg().Name(), fn.Name())
				}
				return true
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			fn := calleeFunc(call)
			if fn == nil || !isWatched(fn.Pkg()) {
				return true
			}
			sig := fn.Type().(*types.Signature)

			// The nearest enclosing function body, and the call's parent.
			var body ast.Node
			for i := len(stack) - 2; i >= 0 && body == nil; i-- {
				switch f := stack[i].(type) {
				case *ast.FuncDecl:
					body = f.Body
				case *ast.FuncLit:
					body = f.Body
				}
			}
			var parent ast.Node
			for i := len(stack) - 2; i >= 0; i-- {
				if _, paren := stack[i].(*ast.ParenExpr); !paren {
					parent = stack[i]
					break
				}
			}

			// The lexical arm: a Decoded must have its Cause looked at.
			for i := 0; i < sig.Results().Len(); i++ {
				if nt, ok := sig.Results().At(i).Type().(*types.Named); ok && nt.Obj().Name() == "Decoded" && isWatched(nt.Obj().Pkg()) {
					checked++
					if body == nil || !mentionsCause(body) {
						bad(call, "%s.%s returns a Decoded whose .Cause is never read in this function", fn.Pkg().Name(), fn.Name())
					}
				}
			}
			if !hasErr(sig) {
				return true
			}
			checked++
			what := fn.Pkg().Name() + "." + fn.Name()

			switch p := parent.(type) {
			case *ast.ExprStmt:
				bad(call, "%s: the result, with its error, is dropped", what)
			case *ast.ReturnStmt:
				// returned: the caller has it
			case *ast.CallExpr:
				if !isSink(calleeName(p)) {
					bad(call, "%s: passed to %s, which is not a sink (%s)", what, calleeName(p), strings.Join(sinks, ", "))
				}
			case *ast.AssignStmt, *ast.ValueSpec:
				var lhs []ast.Expr
				switch p := p.(type) {
				case *ast.AssignStmt:
					lhs = p.Lhs
				case *ast.ValueSpec:
					for _, id := range p.Names {
						lhs = append(lhs, id)
					}
				}
				if len(lhs) == 0 {
					return true
				}
				last := ast.Unparen(lhs[len(lhs)-1])
				id, isID := last.(*ast.Ident)
				switch {
				case !isID:
					bad(call, "%s: its error is stored in %T, which is data, not a refusal", what, last)
				case id.Name == "_":
					bad(call, "%s: its error is discarded with _", what)
				default:
					v := info.Defs[id]
					if v == nil {
						v = info.Uses[id]
					}
					if body == nil || v == nil || !flows(body, v) {
						bad(call, "%s: its error %s never reaches %s or a return", what, id.Name, strings.Join(sinks, "/"))
					}
				}
			default:
				bad(call, "%s: its error is used in a way that does not carry it (%T)", what, parent)
			}
			return true
		})
	}
	sort.Strings(violations)
	return violations, checked, typeErrs
}

// packageFiles parses the package in the current directory, tests excluded.
func packageFiles(t *testing.T, fset *token.FileSet) []*ast.File {
	t.Helper()
	bp, err := build.Default.ImportDir(".", 0)
	if err != nil {
		t.Fatal(err)
	}
	var files []*ast.File
	for _, name := range bp.GoFiles {
		f, err := parser.ParseFile(fset, filepath.Clean(name), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	return files
}

// TestEveryReaderErrorReachesTheRefusalHelper is the gate on this package.
func TestEveryReaderErrorReachesTheRefusalHelper(t *testing.T) {
	needGoTool(t)
	fset, imp := errflowImp()
	files := packageFiles(t, fset)
	violations, checked, typeErrs := errflowCheck(fset, imp, files, errflowWatched, errflowSinks)
	for _, e := range typeErrs {
		t.Errorf("type error (the gate cannot answer): %v", e)
	}
	if checked == 0 {
		t.Fatal("0 calls checked: the gate saw nothing, which is not a pass")
	}
	for _, v := range violations {
		t.Error(v)
	}
	t.Logf("%d calls into %v checked", checked, errflowWatched)
}

const errflowFixtureHead = `package p

import "github.com/go-pdfkit/reader"

type F struct {
	doc *reader.Document
	err error
	Err error
}

func (f *F) latch(err error) bool { f.err = err; return true }

`

// TestTheErrorFlowGateRefusesWhatItIsMeantTo runs the checker on fixtures: a
// control that must pass, and one arm per way of folding a refusal into data.
func TestTheErrorFlowGateRefusesWhatItIsMeantTo(t *testing.T) {
	needGoTool(t)
	fixtures := []struct {
		name, body string
		want       int // violations
	}{
		{"control: latched", `
func (f *F) a(o reader.Object) reader.Object {
	v, err := f.doc.Resolve(o)
	if err != nil {
		f.latch(err)
		return nil
	}
	return v
}
func (f *F) b(o reader.Object) (reader.Object, error) {
	v, err := f.doc.Resolve(o)
	if err != nil {
		return nil, err
	}
	return v, nil
}
func (f *F) c(o reader.Object) (reader.Object, error) { return f.doc.Resolve(o) }
`, 0},
		{"arm: discard with _", `
func (f *F) a(o reader.Object) reader.Object {
	v, _ := f.doc.Resolve(o)
	return v
}
`, 1},
		{"arm: field store", `
func (f *F) a(o reader.Object) reader.Object {
	v, err := f.doc.Resolve(o)
	f.Err = err
	return v
}
`, 1},
		{"arm: continue", `
func (f *F) a(os []reader.Object) {
	for _, o := range os {
		if _, err := f.doc.Resolve(o); err != nil {
			continue
		}
	}
}
`, 1},
		{"arm: bare return", `
func (f *F) a(o reader.Object) {
	_, err := f.doc.Resolve(o)
	if err != nil {
		return
	}
}
`, 1},
		{"arm: dropped result", `
func (f *F) a(o reader.Object) {
	f.doc.Resolve(o)
}
`, 1},
		{"arm: used as a value", `
func (f *F) a() { g := f.doc.Resolve; _ = g }
`, 1},
	}
	fset, imp := errflowImp()
	for _, fx := range fixtures {
		file, err := parser.ParseFile(fset, "fixture.go", errflowFixtureHead+fx.body, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("%s: %v", fx.name, err)
		}
		v, checked, typeErrs := errflowCheck(fset, imp, []*ast.File{file}, errflowWatched, errflowSinks)
		if len(typeErrs) > 0 {
			t.Fatalf("%s: type errors: %v", fx.name, typeErrs)
		}
		if checked == 0 && len(v) == 0 {
			t.Errorf("%s: nothing checked", fx.name)
		}
		if len(v) != fx.want {
			t.Errorf("%s: %d violations, want %d: %v", fx.name, len(v), fx.want, v)
		}
	}
}
