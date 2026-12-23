package analyzers

import (
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// NewBufferAnalyzer returns an analyzer enforcing Gusset Buffer.Bytes()
// lifetime and write-race rules (buffer.go:L249-L263):
//   - Do not call Buffer.Bytes() or use a slice obtained from it after
//     Buffer.Free() or Handle.Close().
//   - Do not return Buffer.Bytes() (or a derived slice) when the Buffer is
//     freed (including via defer Free()) or is a local Buffer not returned
//     alongside the slice.
//   - Do not write to a Buffer's bytes while a Submit job using that Buffer as
//     input is still in flight (before Wait / WaitBuffer / Discard / Close).
func NewBufferAnalyzer(cfg Config) *analysis.Analyzer {
	checkTests := cfg.CheckTests
	a := &analysis.Analyzer{
		Name: "gussetbuf",
		Doc:  "checks Gusset Buffer.Bytes() lifetime and in-flight write-race rules",
		Run: func(pass *analysis.Pass) (any, error) {
			return runBuffer(pass, checkTests)
		},
	}
	a.Flags.BoolVar(&checkTests, "check-tests", cfg.CheckTests, "also check _test.go files")
	return a
}

func runBuffer(pass *analysis.Pass, checkTests bool) (any, error) {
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
					checkBufferFunc(pass, fn.Body)
				}
			case *ast.FuncLit:
				if fn.Body != nil {
					checkBufferFunc(pass, fn.Body)
				}
			}
			return true
		})
	}
	return nil, nil
}

type bufState struct {
	pass         *analysis.Pass
	localBufs    map[*types.Var]bool
	freedBufs    map[*types.Var]bool
	deferredFree map[*types.Var]bool
	closedHandle map[*types.Var]bool
	bufOwner     map[*types.Var]*types.Var
	sliceOfBuf   map[*types.Var]*types.Var
	inFlight     map[*types.Var]bool
}

func checkBufferFunc(pass *analysis.Pass, body *ast.BlockStmt) {
	st := &bufState{
		pass:         pass,
		localBufs:    make(map[*types.Var]bool),
		freedBufs:    make(map[*types.Var]bool),
		deferredFree: make(map[*types.Var]bool),
		closedHandle: make(map[*types.Var]bool),
		bufOwner:     make(map[*types.Var]*types.Var),
		sliceOfBuf:   make(map[*types.Var]*types.Var),
		inFlight:     make(map[*types.Var]bool),
	}
	st.walkBlock(body)
}

func (st *bufState) walkBlock(blk *ast.BlockStmt) {
	if blk == nil {
		return
	}
	for _, stmt := range blk.List {
		st.walkStmt(stmt)
	}
}

func (st *bufState) walkStmt(stmt ast.Stmt) {
	if stmt == nil {
		return
	}
	switch s := stmt.(type) {
	case *ast.BlockStmt:
		st.walkBlock(s)
	case *ast.DeferStmt:
		if recv, method := st.methodCall(s.Call); recv != nil && isGussetBuffer(recv.Type()) && method == "Free" {
			st.deferredFree[recv] = true
		}
	case *ast.AssignStmt:
		st.checkAssign(s)
	case *ast.IncDecStmt:
		st.checkWriteTarget(s.X, s.Pos())
	case *ast.ExprStmt:
		st.checkExpr(s.X)
	case *ast.ReturnStmt:
		st.checkReturn(s)
	case *ast.IfStmt:
		if s.Init != nil {
			st.walkStmt(s.Init)
		}
		st.checkExpr(s.Cond)
		thenSt := st.clone()
		thenSt.walkBlock(s.Body)
		thenTerm := blockTerminates(s.Body)
		if s.Else == nil {
			if !thenTerm {
				st.mergeFrom(thenSt)
			}
		} else {
			elseSt := st.clone()
			elseSt.walkStmt(s.Else)
			elseTerm := stmtTerminates(s.Else)
			switch {
			case !thenTerm && !elseTerm:
				st.mergeFrom(thenSt)
				st.mergeFrom(elseSt)
			case !thenTerm:
				*st = *thenSt
			case !elseTerm:
				*st = *elseSt
			}
		}
	case *ast.ForStmt:
		if s.Init != nil {
			st.walkStmt(s.Init)
		}
		st.checkExpr(s.Cond)
		st.walkBlock(s.Body)
		if s.Post != nil {
			st.walkStmt(s.Post)
		}
	case *ast.RangeStmt:
		st.checkExpr(s.X)
		st.walkBlock(s.Body)
	case *ast.SwitchStmt:
		if s.Init != nil {
			st.walkStmt(s.Init)
		}
		st.checkExpr(s.Tag)
		if s.Body != nil {
			var live []*bufState
			for _, item := range s.Body.List {
				cc, ok := item.(*ast.CaseClause)
				if !ok {
					continue
				}
				caseSt := st.clone()
				for _, e := range cc.List {
					caseSt.checkExpr(e)
				}
				for _, sub := range cc.Body {
					caseSt.walkStmt(sub)
				}
				if !stmtsTerminate(cc.Body) {
					live = append(live, caseSt)
				}
			}
			for _, l := range live {
				st.mergeFrom(l)
			}
		}
	case *ast.CaseClause:
		for _, e := range s.List {
			st.checkExpr(e)
		}
		for _, sub := range s.Body {
			st.walkStmt(sub)
		}
	case *ast.SelectStmt:
		if s.Body != nil {
			var live []*bufState
			for _, item := range s.Body.List {
				cc, ok := item.(*ast.CommClause)
				if !ok {
					continue
				}
				caseSt := st.clone()
				caseSt.walkStmt(cc.Comm)
				for _, sub := range cc.Body {
					caseSt.walkStmt(sub)
				}
				if !stmtsTerminate(cc.Body) {
					live = append(live, caseSt)
				}
			}
			for _, l := range live {
				st.mergeFrom(l)
			}
		}
	case *ast.CommClause:
		st.walkStmt(s.Comm)
		for _, sub := range s.Body {
			st.walkStmt(sub)
		}
	case *ast.DeclStmt:
		if gd, ok := s.Decl.(*ast.GenDecl); ok {
			for _, sp := range gd.Specs {
				if vs, ok := sp.(*ast.ValueSpec); ok {
					for i, val := range vs.Values {
						st.checkExpr(val)
						if i < len(vs.Names) {
							if v, ok := st.pass.TypesInfo.Defs[vs.Names[i]].(*types.Var); ok {
								st.recordBinding(v, val)
							}
						}
					}
				}
			}
		}
	}
}

func (st *bufState) checkAssign(s *ast.AssignStmt) {
	// Check writes to indexed buffer slices (e.g. b[0] = 1 or buf.Bytes()[0] = 1).
	for _, lhs := range s.Lhs {
		st.checkWriteTarget(lhs, s.Pos())
	}
	for _, rhs := range s.Rhs {
		st.checkExpr(rhs)
	}
	// Track bindings: b, err := h.NewBuffer(...) / s := b.Bytes() / s2 := s[a:b]
	if len(s.Rhs) == 1 && len(s.Lhs) >= 1 {
		if lhsVar := st.identVar(s.Lhs[0]); lhsVar != nil {
			st.recordBinding(lhsVar, s.Rhs[0])
		}
		return
	}
	for i := 0; i < len(s.Lhs) && i < len(s.Rhs); i++ {
		if lhsVar := st.identVar(s.Lhs[i]); lhsVar != nil {
			st.recordBinding(lhsVar, s.Rhs[i])
		}
	}
}

func (st *bufState) clone() *bufState {
	return &bufState{
		pass:         st.pass,
		localBufs:    maps.Clone(st.localBufs),
		freedBufs:    maps.Clone(st.freedBufs),
		deferredFree: maps.Clone(st.deferredFree),
		closedHandle: maps.Clone(st.closedHandle),
		bufOwner:     maps.Clone(st.bufOwner),
		sliceOfBuf:   maps.Clone(st.sliceOfBuf),
		inFlight:     maps.Clone(st.inFlight),
	}
}

func (st *bufState) mergeFrom(other *bufState) {
	maps.Copy(st.localBufs, other.localBufs)
	maps.Copy(st.freedBufs, other.freedBufs)
	maps.Copy(st.deferredFree, other.deferredFree)
	maps.Copy(st.closedHandle, other.closedHandle)
	maps.Copy(st.bufOwner, other.bufOwner)
	maps.Copy(st.sliceOfBuf, other.sliceOfBuf)
	maps.Copy(st.inFlight, other.inFlight)
}

func blockTerminates(blk *ast.BlockStmt) bool {
	if blk == nil {
		return false
	}
	return stmtsTerminate(blk.List)
}

func stmtsTerminate(stmts []ast.Stmt) bool {
	if len(stmts) == 0 {
		return false
	}
	return stmtTerminates(stmts[len(stmts)-1])
}

func stmtTerminates(stmt ast.Stmt) bool {
	switch s := stmt.(type) {
	case *ast.ReturnStmt:
		return true
	case *ast.BranchStmt:
		return s.Tok == token.BREAK || s.Tok == token.CONTINUE || s.Tok == token.GOTO
	case *ast.BlockStmt:
		return blockTerminates(s)
	case *ast.IfStmt:
		return s.Else != nil && blockTerminates(s.Body) && stmtTerminates(s.Else)
	case *ast.ExprStmt:
		if call, ok := s.X.(*ast.CallExpr); ok {
			if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "panic" {
				return true
			}
		}
	}
	return false
}

func (st *bufState) recordBinding(lhs *types.Var, rhs ast.Expr) {
	if isGussetBuffer(lhs.Type()) {
		st.localBufs[lhs] = true
		delete(st.freedBufs, lhs)
		delete(st.inFlight, lhs)
		if call, ok := rhs.(*ast.CallExpr); ok {
			if recv, method := st.methodCall(call); recv != nil && isGussetHandle(recv.Type()) {
				switch method {
				case "NewBuffer", "CallBuffer", "WaitBuffer":
					st.bufOwner[lhs] = recv
				}
			}
		}
	}
	if buf := st.bufOfSliceExpr(rhs); buf != nil {
		st.sliceOfBuf[lhs] = buf
	}
}

func (st *bufState) checkWriteTarget(lhs ast.Expr, pos token.Pos) {
	idx, ok := lhs.(*ast.IndexExpr)
	if !ok {
		return
	}
	if buf := st.bufOfSliceExpr(idx.X); buf != nil {
		if st.inFlight[buf] {
			st.pass.Reportf(pos, "gussetbuf: writing to Buffer.Bytes() while Buffer is in flight from Submit; wait for the ticket first")
		}
		if st.freedBufs[buf] {
			st.pass.Reportf(pos, "gussetbuf: slice from Buffer.Bytes() used after Buffer.Free()")
		} else if owner, ok := st.bufOwner[buf]; ok && st.closedHandle[owner] {
			st.pass.Reportf(pos, "gussetbuf: slice from Buffer.Bytes() used after Handle.Close()")
		}
	}
}

func (st *bufState) checkExpr(expr ast.Expr) {
	if expr == nil {
		return
	}
	ast.Inspect(expr, func(n ast.Node) bool {
		// Do not descend into nested function literals; they are checked separately.
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		switch node := n.(type) {
		case *ast.CallExpr:
			// Check builtin copy(dst, src) where dst is a Buffer.Bytes() slice.
			if id, ok := node.Fun.(*ast.Ident); ok && id.Name == "copy" && len(node.Args) >= 1 {
				if _, isBuiltin := st.pass.TypesInfo.Uses[id].(*types.Builtin); isBuiltin {
					if buf := st.bufOfSliceExpr(node.Args[0]); buf != nil && st.inFlight[buf] {
						st.pass.Reportf(node.Pos(), "gussetbuf: writing to Buffer.Bytes() while Buffer is in flight from Submit; wait for the ticket first")
					}
				}
			}
			recv, method := st.methodCall(node)
			if recv == nil {
				return true
			}
			if isGussetBuffer(recv.Type()) {
				switch method {
				case "Free":
					st.freedBufs[recv] = true
				case "Bytes":
					if st.freedBufs[recv] {
						st.pass.Reportf(node.Pos(), "gussetbuf: Buffer.Bytes() called after Buffer.Free()")
					} else if owner, ok := st.bufOwner[recv]; ok && st.closedHandle[owner] {
						st.pass.Reportf(node.Pos(), "gussetbuf: Buffer.Bytes() called after Handle.Close()")
					}
				}
			}
			if isGussetHandle(recv.Type()) {
				switch method {
				case "Close":
					st.closedHandle[recv] = true
					for b, owner := range st.bufOwner {
						if owner == recv {
							delete(st.inFlight, b)
						}
					}
				case "Submit":
					if len(node.Args) >= 2 {
						if argVar := st.identVar(node.Args[1]); argVar != nil && isGussetBuffer(argVar.Type()) {
							st.inFlight[argVar] = true
						}
					}
				case "Wait", "WaitBuffer", "Discard":
					for b := range st.inFlight {
						delete(st.inFlight, b)
					}
				}
			}
		case *ast.Ident:
			if v, ok := st.pass.TypesInfo.Uses[node].(*types.Var); ok {
				if buf, ok := st.sliceOfBuf[v]; ok {
					if st.freedBufs[buf] {
						st.pass.Reportf(node.Pos(), "gussetbuf: slice from Buffer.Bytes() used after Buffer.Free()")
					} else if owner, ok := st.bufOwner[buf]; ok && st.closedHandle[owner] {
						st.pass.Reportf(node.Pos(), "gussetbuf: slice from Buffer.Bytes() used after Handle.Close()")
					}
				}
			}
		}
		return true
	})
}

func (st *bufState) checkReturn(s *ast.ReturnStmt) {
	returnedBufs := make(map[*types.Var]bool)
	for _, res := range s.Results {
		if v := st.identVar(res); v != nil && isGussetBuffer(v.Type()) {
			returnedBufs[v] = true
		}
	}
	for _, res := range s.Results {
		st.checkExpr(res)
		buf := st.bufOfSliceExpr(res)
		if buf == nil {
			continue
		}
		if st.deferredFree[buf] || st.freedBufs[buf] {
			st.pass.Reportf(res.Pos(), "gussetbuf: returning slice from Buffer.Bytes() after Buffer is freed")
		} else if st.localBufs[buf] && !returnedBufs[buf] {
			st.pass.Reportf(res.Pos(), "gussetbuf: returning Buffer.Bytes() without returning *Buffer allows GC to reclaim Rust memory")
		}
	}
}

func (st *bufState) bufOfSliceExpr(expr ast.Expr) *types.Var {
	switch e := expr.(type) {
	case *ast.CallExpr:
		if recv, method := st.methodCall(e); recv != nil && isGussetBuffer(recv.Type()) && method == "Bytes" {
			return recv
		}
	case *ast.Ident:
		if v := st.identVar(e); v != nil {
			if buf, ok := st.sliceOfBuf[v]; ok {
				return buf
			}
		}
	case *ast.SliceExpr:
		return st.bufOfSliceExpr(e.X)
	case *ast.ParenExpr:
		return st.bufOfSliceExpr(e.X)
	}
	return nil
}

func (st *bufState) methodCall(call *ast.CallExpr) (*types.Var, string) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return nil, ""
	}
	return st.identVar(sel.X), sel.Sel.Name
}

func (st *bufState) identVar(expr ast.Expr) *types.Var {
	id, ok := expr.(*ast.Ident)
	if !ok {
		return nil
	}
	if v, ok := st.pass.TypesInfo.Uses[id].(*types.Var); ok {
		return v
	}
	if v, ok := st.pass.TypesInfo.Defs[id].(*types.Var); ok {
		return v
	}
	return nil
}

func isGussetBuffer(t types.Type) bool {
	return isGussetNamedPtr(t, "Buffer")
}

func isGussetHandle(t types.Type) bool {
	return isGussetNamedPtr(t, "Handle")
}

func isGussetNamedPtr(t types.Type, typeName string) bool {
	if t == nil {
		return false
	}
	if ptr, ok := t.Underlying().(*types.Pointer); ok {
		t = ptr.Elem()
	}
	named, ok := t.(*types.Named)
	if !ok {
		return false
	}
	obj := named.Obj()
	if obj == nil || obj.Name() != typeName || obj.Pkg() == nil {
		return false
	}
	pkgPath := obj.Pkg().Path()
	return pkgPath == "github.com/bharathvbcr/gusset" || obj.Pkg().Name() == "gusset"
}
