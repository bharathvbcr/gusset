package analyzers

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// NewSubmitAnalyzer returns an analyzer enforcing Gusset Submit ticket rules
// (submit.go:L76-L97): every ticket returned by (*gusset.Handle).Submit must be
// collected with Wait, WaitBuffer, or Discard (or returned/stored for a caller
// to collect), never discarded or left uncollected.
func NewSubmitAnalyzer(cfg Config) *analysis.Analyzer {
	checkTests := cfg.CheckTests
	a := &analysis.Analyzer{
		Name: "gussetsubmit",
		Doc:  "checks that every Gusset Handle.Submit ticket is collected with Wait, WaitBuffer, or Discard",
		Run: func(pass *analysis.Pass) (any, error) {
			return runSubmit(pass, checkTests)
		},
	}
	a.Flags.BoolVar(&checkTests, "check-tests", cfg.CheckTests, "also check _test.go files")
	return a
}

func runSubmit(pass *analysis.Pass, checkTests bool) (any, error) {
	if pass.TypesInfo == nil {
		return nil, nil
	}
	for _, file := range pass.Files {
		fname := pass.Fset.PositionFor(file.Pos(), true).Filename
		if !checkTests && strings.HasSuffix(fname, "_test.go") {
			continue
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch fn := n.(type) {
			case *ast.FuncDecl:
				if fn.Body != nil {
					checkSubmitFunc(pass, fn.Body)
				}
			case *ast.FuncLit:
				if fn.Body != nil {
					checkSubmitFunc(pass, fn.Body)
				}
			}
			return true
		})
	}
	return nil, nil
}

func checkSubmitFunc(pass *analysis.Pass, body *ast.BlockStmt) {
	type ticketBinding struct {
		v   *types.Var
		pos token.Pos
	}
	var bound []ticketBinding
	boundSet := make(map[*types.Var]bool)

	ast.Inspect(body, func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		switch s := n.(type) {
		case *ast.ExprStmt:
			if call, ok := s.X.(*ast.CallExpr); ok && isHandleSubmitCall(pass, call) {
				pass.Reportf(call.Pos(), "gussetsubmit: Submit ticket is ignored; collect every ticket with Wait, WaitBuffer, or Discard")
			}
		case *ast.AssignStmt:
			if len(s.Rhs) != 1 || len(s.Lhs) < 1 {
				return true
			}
			call, ok := s.Rhs[0].(*ast.CallExpr)
			if !ok || !isHandleSubmitCall(pass, call) {
				return true
			}
			lhs0 := s.Lhs[0]
			id, ok := lhs0.(*ast.Ident)
			if !ok {
				// Assigned directly into a slice/map/struct field (e.g. tickets[i], err = h.Submit(...)).
				return true
			}
			if id.Name == "_" {
				pass.Reportf(call.Pos(), "gussetsubmit: Submit ticket is discarded; collect every ticket with Wait, WaitBuffer, or Discard")
				return true
			}
			var v *types.Var
			if def, ok := pass.TypesInfo.Defs[id].(*types.Var); ok {
				v = def
			} else if use, ok := pass.TypesInfo.Uses[id].(*types.Var); ok {
				v = use
			}
			if v != nil && !boundSet[v] {
				boundSet[v] = true
				bound = append(bound, ticketBinding{v: v, pos: call.Pos()})
			}
		}
		return true
	})

	if len(bound) == 0 {
		return
	}

	// Determine which bound ticket variables are collected or escape to a caller/storage.
	collected := make(map[*types.Var]bool)
	markExpr := func(e ast.Expr) {
		ast.Inspect(e, func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if !ok {
				return true
			}
			if v, ok := pass.TypesInfo.Uses[id].(*types.Var); ok && boundSet[v] {
				collected[v] = true
			}
			return true
		})
	}

	ast.Inspect(body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			if isNonCollectingLogCall(pass, node) {
				return true
			}
			for _, arg := range node.Args {
				markExpr(arg)
			}
		case *ast.ReturnStmt:
			for _, res := range node.Results {
				markExpr(res)
			}
		case *ast.SendStmt:
			markExpr(node.Value)
		case *ast.CompositeLit:
			for _, elt := range node.Elts {
				markExpr(elt)
			}
		case *ast.AssignStmt:
			// Ignore `_ = ticket` (blank discard does not collect).
			for i, rhs := range node.Rhs {
				if i < len(node.Lhs) {
					if id, ok := node.Lhs[i].(*ast.Ident); ok && id.Name == "_" {
						continue
					}
				}
				markExpr(rhs)
			}
		}
		return true
	})

	for _, b := range bound {
		if !collected[b.v] {
			pass.Reportf(b.pos, "gussetsubmit: Submit ticket %q is never collected with Wait, WaitBuffer, or Discard", b.v.Name())
		}
	}
}

func isHandleSubmitCall(pass *analysis.Pass, call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Submit" {
		return false
	}
	tv, ok := pass.TypesInfo.Types[sel.X]
	if !ok {
		return false
	}
	return isGussetHandle(tv.Type)
}

func isNonCollectingLogCall(pass *analysis.Pass, call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	if id, ok := sel.X.(*ast.Ident); ok {
		if pkgName, ok := pass.TypesInfo.Uses[id].(*types.PkgName); ok {
			switch pkgName.Imported().Path() {
			case "fmt", "log", "log/slog":
				return true
			}
		}
	}
	return false
}
