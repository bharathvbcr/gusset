package analyzer

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
)

// runLifetimeChecks performs type-checked analysis of Gusset Buffer and Submit
// ticket lifetimes:
//  1. Buffer.Bytes() slice use after Buffer.Free() or Handle.Close(), or
//     escaping a function that has defer Buffer.Free() / defer Handle.Close().
//  2. Missing Buffer.Free() on locally created Buffers that do not escape.
//  3. Writes to an input Buffer (via Buffer.Bytes() or a derived slice) while
//     a Submit job using that Buffer is in flight (before Wait/WaitBuffer/Discard/Close).
//  4. Uncollected Submit tickets (discarded or never passed to Wait/WaitBuffer/Discard).
func runLifetimeChecks(pass *analysis.Pass) {
	// Skip Gusset's own core package implementation (package gusset itself),
	// where Buffer/Handle methods are implemented internally, and Gusset's own
	// tests/pitfalls suite, which deliberately omits Buffer.Free() and Wait()
	// to test Gusset's runtime AddCleanup and ErrTooManyUncollected backstops.
	if pass.Pkg != nil {
		pkgPath := pass.Pkg.Path()
		if isGussetPkgPath(pkgPath) && !strings.HasSuffix(pass.Pkg.Name(), "_test") {
			return
		}
		if strings.TrimSuffix(pkgPath, "_test") == "github.com/bharathvbcr/gusset/tests/pitfalls" {
			return
		}
	}

	insp := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)
	nodeFilter := []ast.Node{
		(*ast.FuncDecl)(nil),
		(*ast.FuncLit)(nil),
	}
	insp.Preorder(nodeFilter, func(n ast.Node) {
		var body *ast.BlockStmt
		switch fn := n.(type) {
		case *ast.FuncDecl:
			body = fn.Body
		case *ast.FuncLit:
			body = fn.Body
		}
		if body == nil {
			return
		}
		checkFuncBody(pass, body)
	})
}

func isGussetPkgPath(path string) bool {
	return path == "gusset" || path == "github.com/bharathvbcr/gusset" || strings.HasSuffix(path, "/gusset")
}

func isGussetType(t types.Type, typeName string) bool {
	if t == nil {
		return false
	}
	if ptr, ok := t.(*types.Pointer); ok {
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
	return isGussetPkgPath(obj.Pkg().Path())
}

// methodCall extracts (receiverObj, receiverType, methodName) for a method call
// expression like `x.Method(...)`.
func methodCall(pass *analysis.Pass, call *ast.CallExpr) (types.Object, types.Type, string, bool) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return nil, nil, "", false
	}
	recvType := pass.TypesInfo.TypeOf(sel.X)
	if recvType == nil {
		return nil, nil, "", false
	}
	var recvObj types.Object
	if id, ok := sel.X.(*ast.Ident); ok {
		recvObj = pass.TypesInfo.ObjectOf(id)
	}
	return recvObj, recvType, sel.Sel.Name, true
}

type bufState struct {
	obj       types.Object
	declPos   token.Pos
	handleObj types.Object // owning *Handle, if known
	freed     bool
	deferred  bool // defer buf.Free() seen
	escaped   bool // returned, stored in field/container/global, or passed to ownership-taking fn
	inFlight  bool // passed to Submit and not yet Waited/Discarded/Closed
	ticketObj types.Object
}

type sliceAlias struct {
	bufObj types.Object
	pos    token.Pos
}

type ticketState struct {
	obj       types.Object
	declPos   token.Pos
	bufObj    types.Object // input *Buffer, if Submit took a *Buffer
	collected bool
	escaped   bool
}

type funcTracker struct {
	pass           *analysis.Pass
	buffers        map[types.Object]*bufState
	slices         map[types.Object]*sliceAlias
	tickets        map[types.Object]*ticketState
	closedHandles  map[types.Object]bool
	deferredClose  map[types.Object]bool
	reportedSlice  map[token.Pos]bool
	reportedWrite  map[token.Pos]bool
	reportedTicket map[token.Pos]bool
}

func newFuncTracker(pass *analysis.Pass) *funcTracker {
	return &funcTracker{
		pass:           pass,
		buffers:        make(map[types.Object]*bufState),
		slices:         make(map[types.Object]*sliceAlias),
		tickets:        make(map[types.Object]*ticketState),
		closedHandles:  make(map[types.Object]bool),
		deferredClose:  make(map[types.Object]bool),
		reportedSlice:  make(map[token.Pos]bool),
		reportedWrite:  make(map[token.Pos]bool),
		reportedTicket: make(map[token.Pos]bool),
	}
}

func checkFuncBody(pass *analysis.Pass, body *ast.BlockStmt) {
	ft := newFuncTracker(pass)
	ft.walkStmts(body.List)
	ft.finalize()
}

func (ft *funcTracker) getOrCreateBuf(obj types.Object, pos token.Pos, handleObj types.Object) *bufState {
	if obj == nil {
		return nil
	}
	if bs, ok := ft.buffers[obj]; ok {
		if handleObj != nil && bs.handleObj == nil {
			bs.handleObj = handleObj
		}
		return bs
	}
	bs := &bufState{
		obj:       obj,
		declPos:   pos,
		handleObj: handleObj,
	}
	ft.buffers[obj] = bs
	return bs
}

func (ft *funcTracker) walkStmts(stmts []ast.Stmt) {
	for i, stmt := range stmts {
		if ft.isExpectedFailSubmit(stmt, stmts, i) {
			continue
		}
		ft.walkStmt(stmt)
	}
}

// isExpectedFailSubmit detects the test pattern where a Submit call is
// immediately followed by an assertion that it failed (e.g. `if err == nil` or
// `if !errors.Is(err, ...)`), so no live ticket is expected to exist.
func (ft *funcTracker) isExpectedFailSubmit(stmt ast.Stmt, stmts []ast.Stmt, idx int) bool {
	as, ok := stmt.(*ast.AssignStmt)
	if !ok || len(as.Rhs) != 1 || len(as.Lhs) < 2 || !isBlankIdent(as.Lhs[0]) {
		return false
	}
	call, ok := as.Rhs[0].(*ast.CallExpr)
	if !ok {
		return false
	}
	_, recvType, name, ok := methodCall(ft.pass, call)
	if !ok || !isGussetType(recvType, "Handle") || name != "Submit" {
		return false
	}
	if idx+1 >= len(stmts) {
		return false
	}
	errIdent, ok := as.Lhs[1].(*ast.Ident)
	if !ok || errIdent.Name == "_" {
		return false
	}
	// Check up to the next 3 statements (allowing e.g. `cancel()` before the error check).
	limit := idx + 4
	if limit > len(stmts) {
		limit = len(stmts)
	}
	for j := idx + 1; j < limit; j++ {
		if nextIf, ok := stmts[j].(*ast.IfStmt); ok {
			if isErrExpectedFailureCheck(nextIf.Cond, errIdent.Name) {
				return true
			}
		}
	}
	return false
}

func isErrExpectedFailureCheck(cond ast.Expr, errName string) bool {
	if cond == nil {
		return false
	}
	found := false
	ast.Inspect(cond, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.BinaryExpr:
			if node.Op == token.EQL &&
				((isIdentNamed(node.X, errName) && isIdentNamed(node.Y, "nil")) ||
					(isIdentNamed(node.Y, errName) && isIdentNamed(node.X, "nil"))) {
				found = true
				return false
			}
		case *ast.UnaryExpr:
			// e.g. `!errors.Is(err, ...)`
			if node.Op == token.NOT {
				if c, ok := node.X.(*ast.CallExpr); ok {
					for _, arg := range c.Args {
						if isIdentNamed(arg, errName) {
							found = true
							return false
						}
					}
				}
			}
		}
		return true
	})
	return found
}

func (ft *funcTracker) walkStmt(stmt ast.Stmt) {
	if stmt == nil {
		return
	}
	switch s := stmt.(type) {
	case *ast.BlockStmt:
		ft.walkStmts(s.List)
	case *ast.DeclStmt:
		ft.checkDeclStmt(s)
	case *ast.AssignStmt:
		ft.checkAssignStmt(s)
	case *ast.ExprStmt:
		ft.checkExprStmt(s)
	case *ast.DeferStmt:
		ft.checkDeferStmt(s)
	case *ast.GoStmt:
		ft.checkGoStmt(s)
	case *ast.ReturnStmt:
		ft.checkReturnStmt(s)
	case *ast.SendStmt:
		ft.checkSendStmt(s)
	case *ast.IfStmt:
		if s.Init != nil {
			ft.checkIfInitStmt(s)
		}
		ft.checkExprReadsAndCalls(s.Cond)
		snap := ft.snapshotControlState()
		ft.walkStmt(s.Body)
		bodyTerminates := blockTerminates(s.Body)
		if s.Else != nil {
			if bodyTerminates {
				ft.restoreControlState(snap)
			}
			ft.walkStmt(s.Else)
		} else if bodyTerminates {
			// Early-return branch (e.g. `if b == nil { buf.Free(); return }`)
			// does not affect the fall-through path.
			ft.restoreControlState(snap)
		}
	case *ast.ForStmt:
		if s.Init != nil {
			ft.walkStmt(s.Init)
		}
		ft.checkExprReadsAndCalls(s.Cond)
		ft.walkStmt(s.Body)
		if s.Post != nil {
			ft.walkStmt(s.Post)
		}
	case *ast.RangeStmt:
		ft.checkExprReadsAndCalls(s.X)
		ft.walkStmt(s.Body)
	case *ast.SwitchStmt:
		if s.Init != nil {
			ft.walkStmt(s.Init)
		}
		ft.checkExprReadsAndCalls(s.Tag)
		if s.Body != nil {
			for _, cc := range s.Body.List {
				if clause, ok := cc.(*ast.CaseClause); ok {
					for _, e := range clause.List {
						ft.checkExprReadsAndCalls(e)
					}
					ft.walkStmts(clause.Body)
				}
			}
		}
	case *ast.TypeSwitchStmt:
		if s.Init != nil {
			ft.walkStmt(s.Init)
		}
		ft.walkStmt(s.Assign)
		if s.Body != nil {
			for _, cc := range s.Body.List {
				if clause, ok := cc.(*ast.CaseClause); ok {
					ft.walkStmts(clause.Body)
				}
			}
		}
	case *ast.SelectStmt:
		if s.Body != nil {
			for _, cc := range s.Body.List {
				if clause, ok := cc.(*ast.CommClause); ok {
					ft.walkStmt(clause.Comm)
					ft.walkStmts(clause.Body)
				}
			}
		}
	case *ast.LabeledStmt:
		ft.walkStmt(s.Stmt)
	case *ast.IncDecStmt:
		ft.checkWriteTarget(s.X, s.Pos())
	}
}

// checkIfInitStmt handles `if _, err := h.Submit(...); err == nil { ... }`
// (error-assertion tests where Submit is expected to fail and no ticket is
// produced).
func (ft *funcTracker) checkIfInitStmt(s *ast.IfStmt) {
	if as, ok := s.Init.(*ast.AssignStmt); ok && len(as.Rhs) == 1 {
		if call, ok := as.Rhs[0].(*ast.CallExpr); ok {
			if _, recvType, name, ok := methodCall(ft.pass, call); ok && isGussetType(recvType, "Handle") && name == "Submit" {
				if len(as.Lhs) >= 1 && isBlankIdent(as.Lhs[0]) && isErrExpectedNilFailureCheck(s.Cond) {
					// e.g. `if _, err := h.Submit(ctx, bad); err == nil { t.Fatal(...) }`
					return
				}
			}
		}
	}
	ft.walkStmt(s.Init)
}

func isErrExpectedNilFailureCheck(cond ast.Expr) bool {
	if cond == nil {
		return false
	}
	found := false
	ast.Inspect(cond, func(n ast.Node) bool {
		bin, ok := n.(*ast.BinaryExpr)
		if !ok || bin.Op != token.EQL {
			return true
		}
		if isIdentNamed(bin.X, "err") && isIdentNamed(bin.Y, "nil") {
			found = true
			return false
		}
		if isIdentNamed(bin.Y, "err") && isIdentNamed(bin.X, "nil") {
			found = true
			return false
		}
		return true
	})
	return found
}

func isBlankIdent(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == "_"
}

func isIdentNamed(e ast.Expr, name string) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == name
}

func (ft *funcTracker) checkDeclStmt(s *ast.DeclStmt) {
	gd, ok := s.Decl.(*ast.GenDecl)
	if !ok || gd.Tok != token.VAR {
		return
	}
	for _, spec := range gd.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		for i, rhs := range vs.Values {
			ft.checkExprReadsAndCalls(rhs)
			if i < len(vs.Names) {
				ft.trackBinding(vs.Names[i], rhs)
			}
		}
	}
}

func (ft *funcTracker) checkAssignStmt(s *ast.AssignStmt) {
	// First check all RHS expressions for reads, calls, and Submit/Buffer creations.
	for _, rhs := range s.Rhs {
		ft.checkExprReadsAndCalls(rhs)
	}

	// Check LHS writes (e.g., `s[0] = 1`, `buf.Bytes()[0] = 1`, `globalSlice = s`, `obj.field = buf`).
	for i, lhs := range s.Lhs {
		ft.checkWriteTarget(lhs, s.Pos())
		var rhs ast.Expr
		if i < len(s.Rhs) {
			rhs = s.Rhs[i]
		}
		// Check if RHS is a tracked Buffer or Ticket or Slice escaping into a
		// non-local destination (struct field, index, pointer deref, package var).
		if rhs != nil && isEscapingDestination(ft.pass, lhs) {
			ft.markEscapedExpr(rhs, lhs.Pos())
		}
	}

	// Track multi-value call assignments like `buf, err := h.NewBuffer(...)`
	// or `ticket, err := h.Submit(...)`.
	if len(s.Rhs) == 1 {
		if call, ok := s.Rhs[0].(*ast.CallExpr); ok {
			if ft.handleSpecialCallAssign(s.Lhs, call) {
				return
			}
		}
	}

	// Track 1-to-1 bindings (`s := buf.Bytes()`, `s2 := s[:n]`).
	if len(s.Lhs) == len(s.Rhs) {
		for i := range s.Lhs {
			ft.trackBinding(s.Lhs[i], s.Rhs[i])
		}
	}
}

func (ft *funcTracker) handleSpecialCallAssign(lhs []ast.Expr, call *ast.CallExpr) bool {
	recvObj, recvType, name, ok := methodCall(ft.pass, call)
	if !ok {
		return false
	}
	if isGussetType(recvType, "Handle") {
		switch name {
		case "NewBuffer", "CallBuffer", "WaitBuffer":
			if name == "WaitBuffer" && len(call.Args) >= 2 {
				ft.markTicketCollected(call.Args[1])
			}
			if len(lhs) >= 1 {
				if id, ok := lhs[0].(*ast.Ident); ok && id.Name != "_" {
					if obj := ft.pass.TypesInfo.ObjectOf(id); obj != nil {
						bs := ft.getOrCreateBuf(obj, id.Pos(), recvObj)
						// Reset state if variable is reassigned.
						bs.freed = false
						bs.inFlight = false
					}
				}
			}
			return true
		case "Submit":
			var inputBufObj types.Object
			if len(call.Args) >= 2 {
				if id, ok := call.Args[1].(*ast.Ident); ok {
					if isGussetType(ft.pass.TypesInfo.TypeOf(id), "Buffer") {
						inputBufObj = ft.pass.TypesInfo.ObjectOf(id)
					}
				}
			}
			if len(lhs) >= 1 {
				if isBlankIdent(lhs[0]) {
					if !ft.reportedTicket[call.Pos()] {
						ft.reportedTicket[call.Pos()] = true
						ft.pass.Reportf(call.Pos(), "uncollected Submit ticket: ticket is discarded without Wait, WaitBuffer, or Discard")
					}
				} else if id, ok := lhs[0].(*ast.Ident); ok {
					if obj := ft.pass.TypesInfo.ObjectOf(id); obj != nil {
						ft.tickets[obj] = &ticketState{
							obj:     obj,
							declPos: id.Pos(),
							bufObj:  inputBufObj,
						}
						if inputBufObj != nil {
							bs := ft.getOrCreateBuf(inputBufObj, id.Pos(), recvObj)
							bs.inFlight = true
							bs.ticketObj = obj
						}
					}
				}
			}
			return true
		case "Wait":
			if len(call.Args) >= 2 {
				ft.markTicketCollected(call.Args[1])
			}
			return true
		}
	}
	return false
}

func (ft *funcTracker) trackBinding(lhs, rhs ast.Expr) {
	id, ok := lhs.(*ast.Ident)
	if !ok || id.Name == "_" {
		return
	}
	lhsObj := ft.pass.TypesInfo.ObjectOf(id)
	if lhsObj == nil {
		return
	}
	// If rhs is `buf.Bytes()`, bind lhsObj as a slice alias of buf ONLY if
	// buf is currently live (calling Bytes() after Free/Close is documented to
	// return nil and is not a dangling slice).
	if bufObj, ok := ft.bytesCallReceiver(rhs); ok {
		if bs, exists := ft.buffers[bufObj]; exists {
			if bs.freed || (bs.handleObj != nil && ft.closedHandles[bs.handleObj]) {
				delete(ft.slices, lhsObj)
				return
			}
		}
		ft.slices[lhsObj] = &sliceAlias{bufObj: bufObj, pos: rhs.Pos()}
		return
	}
	// If rhs is a sub-slice of a tracked slice (`s[a:b]`) or direct alias (`s2 := s`), propagate.
	if bufObj, ok := ft.sliceOrigin(rhs); ok {
		ft.slices[lhsObj] = &sliceAlias{bufObj: bufObj, pos: rhs.Pos()}
		return
	}
	// If lhsObj was previously a slice alias and is now reassigned to something else, clear it.
	delete(ft.slices, lhsObj)
}

func (ft *funcTracker) checkExprStmt(s *ast.ExprStmt) {
	call, ok := s.X.(*ast.CallExpr)
	if !ok {
		ft.checkExprReadsAndCalls(s.X)
		return
	}
	// Bare `h.Submit(...)` without assigning the ticket.
	if _, recvType, name, ok := methodCall(ft.pass, call); ok && isGussetType(recvType, "Handle") && name == "Submit" {
		if !ft.reportedTicket[call.Pos()] {
			ft.reportedTicket[call.Pos()] = true
			ft.pass.Reportf(call.Pos(), "uncollected Submit ticket: result of Submit is ignored without Wait, WaitBuffer, or Discard")
		}
	}
	ft.checkCallExpr(call)
}

func (ft *funcTracker) checkDeferStmt(s *ast.DeferStmt) {
	if s.Call == nil {
		return
	}
	if recvObj, recvType, name, ok := methodCall(ft.pass, s.Call); ok {
		if isGussetType(recvType, "Buffer") && name == "Free" && recvObj != nil {
			bs := ft.getOrCreateBuf(recvObj, s.Pos(), nil)
			bs.deferred = true
			return
		}
		if isGussetType(recvType, "Handle") && name == "Close" && recvObj != nil {
			ft.deferredClose[recvObj] = true
			return
		}
		if isGussetType(recvType, "Handle") && (name == "Discard" || name == "Wait" || name == "WaitBuffer") {
			ft.handleCollectionCall(s.Call, name)
			return
		}
	}
	// Check deferred closure for `buf.Free()`, `h.Close()`, `h.Discard(tk)`.
	if lit, ok := s.Call.Fun.(*ast.FuncLit); ok && lit.Body != nil {
		ast.Inspect(lit.Body, func(n ast.Node) bool {
			c, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			recvObj, recvType, name, ok := methodCall(ft.pass, c)
			if !ok {
				return true
			}
			if isGussetType(recvType, "Buffer") && name == "Free" && recvObj != nil {
				bs := ft.getOrCreateBuf(recvObj, c.Pos(), nil)
				bs.deferred = true
			} else if isGussetType(recvType, "Handle") && name == "Close" && recvObj != nil {
				ft.deferredClose[recvObj] = true
			} else if isGussetType(recvType, "Handle") && (name == "Discard" || name == "Wait" || name == "WaitBuffer") {
				ft.handleCollectionCall(c, name)
			}
			return true
		})
	}
}

func (ft *funcTracker) checkGoStmt(s *ast.GoStmt) {
	if s.Call == nil {
		return
	}
	// Any goroutine spawned while an input Buffer is in-flight that writes to
	// that Buffer's bytes is a concurrent write race.
	ast.Inspect(s.Call, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.AssignStmt:
			for _, lhs := range node.Lhs {
				ft.checkWriteTarget(lhs, node.Pos())
			}
		case *ast.CallExpr:
			ft.checkMutatingCall(node)
			// Also detect goroutines that collect a ticket or free a buffer.
			if recvObj, recvType, name, ok := methodCall(ft.pass, node); ok {
				if isGussetType(recvType, "Buffer") && name == "Free" && recvObj != nil {
					if bs, ok := ft.buffers[recvObj]; ok {
						bs.freed = true
					}
				} else if isGussetType(recvType, "Handle") && (name == "Wait" || name == "WaitBuffer" || name == "Discard") {
					ft.handleCollectionCall(node, name)
				}
			}
		}
		return true
	})
	// Arguments passed to `go fn(buf, ticket)` escape the spawning function's local scope.
	for _, arg := range s.Call.Args {
		ft.markEscapedExpr(arg, arg.Pos())
	}
}

func (ft *funcTracker) checkReturnStmt(s *ast.ReturnStmt) {
	for _, res := range s.Results {
		ft.checkExprReadsAndCalls(res)
		// Returning a Buffer or Ticket transfers ownership to the caller.
		if id, ok := res.(*ast.Ident); ok {
			obj := ft.pass.TypesInfo.ObjectOf(id)
			if bs, ok := ft.buffers[obj]; ok {
				bs.escaped = true
			}
			if ts, ok := ft.tickets[obj]; ok {
				ts.escaped = true
			}
		}
		// Returning a Buffer.Bytes() slice while defer buf.Free() or defer h.Close()
		// is active is a use-after-free escape!
		if bufObj, ok := ft.sliceOrigin(res); ok {
			ft.checkSliceEscapeOnReturn(bufObj, res.Pos())
		}
	}
}

func (ft *funcTracker) checkSliceEscapeOnReturn(bufObj types.Object, pos token.Pos) {
	bs, ok := ft.buffers[bufObj]
	if !ok {
		return
	}
	if bs.deferred || bs.freed {
		if !ft.reportedSlice[pos] {
			ft.reportedSlice[pos] = true
			ft.pass.Reportf(pos, "Buffer.Bytes() slice escapes function after Buffer.Free(); copy bytes before returning")
		}
		return
	}
	if bs.handleObj != nil && (ft.deferredClose[bs.handleObj] || ft.closedHandles[bs.handleObj]) {
		if !ft.reportedSlice[pos] {
			ft.reportedSlice[pos] = true
			ft.pass.Reportf(pos, "Buffer.Bytes() slice escapes function after Handle.Close(); copy bytes before returning")
		}
	}
}

func (ft *funcTracker) checkSendStmt(s *ast.SendStmt) {
	ft.checkExprReadsAndCalls(s.Value)
	ft.markEscapedExpr(s.Value, s.Pos())
}

func (ft *funcTracker) markEscapedExpr(e ast.Expr, pos token.Pos) {
	if id, ok := e.(*ast.Ident); ok {
		obj := ft.pass.TypesInfo.ObjectOf(id)
		if bs, ok := ft.buffers[obj]; ok {
			bs.escaped = true
		}
		if ts, ok := ft.tickets[obj]; ok {
			ts.escaped = true
		}
	}
	if bufObj, ok := ft.sliceOrigin(e); ok {
		if bs, ok := ft.buffers[bufObj]; ok {
			if bs.deferred || bs.freed {
				if !ft.reportedSlice[pos] {
					ft.reportedSlice[pos] = true
					ft.pass.Reportf(pos, "Buffer.Bytes() slice stored into escaping location while Buffer is freed")
				}
			} else if bs.handleObj != nil && (ft.deferredClose[bs.handleObj] || ft.closedHandles[bs.handleObj]) {
				if !ft.reportedSlice[pos] {
					ft.reportedSlice[pos] = true
					ft.pass.Reportf(pos, "Buffer.Bytes() slice stored into escaping location while Handle is closed")
				}
			}
		}
	}
}

func (ft *funcTracker) checkExprReadsAndCalls(expr ast.Expr) {
	if expr == nil {
		return
	}
	ast.Inspect(expr, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.FuncLit:
			// Handled separately by Preorder; do not double-count inner body,
			// but check if the closure captures a buffer or ticket.
			ast.Inspect(node.Body, func(inner ast.Node) bool {
				if id, ok := inner.(*ast.Ident); ok {
					obj := ft.pass.TypesInfo.ObjectOf(id)
					if ts, ok := ft.tickets[obj]; ok {
						// Closure may collect ticket; check for Wait/WaitBuffer/Discard inside.
						_ = ts
					}
				}
				return true
			})
			return false
		case *ast.CompositeLit:
			for _, elt := range node.Elts {
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					ft.markEscapedExpr(kv.Value, kv.Value.Pos())
				} else {
					ft.markEscapedExpr(elt, elt.Pos())
				}
			}
		case *ast.CallExpr:
			ft.checkCallExpr(node)
			return false
		case *ast.Ident:
			ft.checkSliceUse(node)
		}
		return true
	})
}

func (ft *funcTracker) checkCallExpr(call *ast.CallExpr) {
	// First check arguments for slice uses and mutations.
	ft.checkMutatingCall(call)

	recvObj, recvType, name, ok := methodCall(ft.pass, call)
	if ok {
		if isGussetType(recvType, "Buffer") {
			switch name {
			case "Free":
				if recvObj != nil {
					bs := ft.getOrCreateBuf(recvObj, call.Pos(), nil)
					bs.freed = true
				}
				return
			case "Bytes":
				// Calling buf.Bytes() itself is safe (returns nil after Free/Close),
				// so no diagnostic on the call itself.
				return
			}
		}
		if isGussetType(recvType, "Handle") {
			switch name {
			case "Close":
				if recvObj != nil {
					ft.closedHandles[recvObj] = true
					// Closing a handle ends all in-flight jobs on that handle.
					for _, bs := range ft.buffers {
						if bs.handleObj == recvObj {
							bs.inFlight = false
						}
					}
				}
				return
			case "Wait", "WaitBuffer", "Discard":
				ft.handleCollectionCall(call, name)
				return
			case "Submit", "CallBuffer":
				// Input *Buffer passed to Submit/CallBuffer is NOT freed by Gusset.
				for _, arg := range call.Args {
					ft.checkExprReadsAndCalls(arg)
				}
				return
			}
		}
	}

	// For any other function call, inspect arguments for slice reads and mark
	// any Buffer or Ticket passed as an argument as escaped (e.g. helper func,
	// append(tickets, tk), etc.).
	for _, arg := range call.Args {
		ft.checkExprReadsAndCalls(arg)
		if id, ok := arg.(*ast.Ident); ok {
			obj := ft.pass.TypesInfo.ObjectOf(id)
			if bs, ok := ft.buffers[obj]; ok {
				// Note: passing `buf` to a helper (except runtime.KeepAlive) may transfer ownership.
				if !isKeepAliveCall(call) {
					bs.escaped = true
				}
			}
			if ts, ok := ft.tickets[obj]; ok {
				if !isKeepAliveCall(call) {
					ts.escaped = true
				}
			}
		}
	}
}

func isKeepAliveCall(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	return sel.Sel.Name == "KeepAlive"
}

func (ft *funcTracker) handleCollectionCall(call *ast.CallExpr, method string) {
	argIdx := 1
	if method == "Discard" {
		argIdx = 0
	}
	if len(call.Args) > argIdx {
		ft.markTicketCollected(call.Args[argIdx])
	}
}

func (ft *funcTracker) markTicketCollected(arg ast.Expr) {
	id, ok := arg.(*ast.Ident)
	if !ok {
		return
	}
	obj := ft.pass.TypesInfo.ObjectOf(id)
	if obj == nil {
		return
	}
	if ts, ok := ft.tickets[obj]; ok {
		ts.collected = true
		if ts.bufObj != nil {
			if bs, ok := ft.buffers[ts.bufObj]; ok {
				bs.inFlight = false
			}
		}
	}
	// Also clear any buffer whose ticketObj matches obj.
	for _, bs := range ft.buffers {
		if bs.ticketObj == obj {
			bs.inFlight = false
		}
	}
}

func (ft *funcTracker) checkSliceUse(id *ast.Ident) {
	obj := ft.pass.TypesInfo.ObjectOf(id)
	if obj == nil {
		return
	}
	alias, ok := ft.slices[obj]
	if !ok {
		return
	}
	bs, ok := ft.buffers[alias.bufObj]
	if !ok {
		return
	}
	if bs.freed {
		if !ft.reportedSlice[id.Pos()] {
			ft.reportedSlice[id.Pos()] = true
			ft.pass.Reportf(id.Pos(), "Buffer.Bytes() slice %s used after Buffer.Free()", id.Name)
		}
		return
	}
	if bs.handleObj != nil && ft.closedHandles[bs.handleObj] {
		if !ft.reportedSlice[id.Pos()] {
			ft.reportedSlice[id.Pos()] = true
			ft.pass.Reportf(id.Pos(), "Buffer.Bytes() slice %s used after Handle.Close()", id.Name)
		}
	}
}

// checkWriteTarget checks LHS of an assignment or inc/dec for writes into an
// in-flight input Buffer (e.g., `s[i] = ...`, `buf.Bytes()[i] = ...`).
func (ft *funcTracker) checkWriteTarget(lhs ast.Expr, pos token.Pos) {
	idx, ok := lhs.(*ast.IndexExpr)
	if !ok {
		return
	}
	bufObj, ok := ft.sliceOrigin(idx.X)
	if !ok {
		return
	}
	ft.reportInFlightWrite(bufObj, pos)
}

// checkMutatingCall checks calls that mutate a []byte destination, such as
// `copy(dst, src)`, `clear(dst)`, `r.Read(dst)`, `io.ReadFull(r, dst)`,
// `io.ReadAtLeast(r, dst, n)`.
func (ft *funcTracker) checkMutatingCall(call *ast.CallExpr) {
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		if (fn.Name == "copy" || fn.Name == "clear") && len(call.Args) >= 1 {
			if bufObj, ok := ft.sliceOrigin(call.Args[0]); ok {
				ft.reportInFlightWrite(bufObj, call.Pos())
			}
		}
	case *ast.SelectorExpr:
		switch fn.Sel.Name {
		case "Read":
			if len(call.Args) >= 1 {
				if bufObj, ok := ft.sliceOrigin(call.Args[0]); ok {
					ft.reportInFlightWrite(bufObj, call.Pos())
				}
			}
		case "ReadFull", "ReadAtLeast":
			if len(call.Args) >= 2 {
				if bufObj, ok := ft.sliceOrigin(call.Args[1]); ok {
					ft.reportInFlightWrite(bufObj, call.Pos())
				}
			}
		}
	}
}

func (ft *funcTracker) reportInFlightWrite(bufObj types.Object, pos token.Pos) {
	bs, ok := ft.buffers[bufObj]
	if !ok {
		return
	}
	if bs.inFlight {
		if !ft.reportedWrite[pos] {
			ft.reportedWrite[pos] = true
			ft.pass.Reportf(pos, "concurrent write to input Buffer %s while Submit job is in flight (before Wait/WaitBuffer)", bufObj.Name())
		}
	}
}

func (ft *funcTracker) bytesCallReceiver(expr ast.Expr) (types.Object, bool) {
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return nil, false
	}
	recvObj, recvType, name, ok := methodCall(ft.pass, call)
	if !ok || !isGussetType(recvType, "Buffer") || name != "Bytes" || recvObj == nil {
		return nil, false
	}
	return recvObj, true
}

func (ft *funcTracker) sliceOrigin(expr ast.Expr) (types.Object, bool) {
	switch e := expr.(type) {
	case *ast.Ident:
		obj := ft.pass.TypesInfo.ObjectOf(e)
		if alias, ok := ft.slices[obj]; ok {
			return alias.bufObj, true
		}
	case *ast.SliceExpr:
		return ft.sliceOrigin(e.X)
	case *ast.ParenExpr:
		return ft.sliceOrigin(e.X)
	case *ast.CallExpr:
		return ft.bytesCallReceiver(e)
	}
	return nil, false
}

func isEscapingDestination(pass *analysis.Pass, lhs ast.Expr) bool {
	switch e := lhs.(type) {
	case *ast.SelectorExpr, *ast.IndexExpr, *ast.StarExpr:
		return true
	case *ast.Ident:
		obj := pass.TypesInfo.ObjectOf(e)
		if obj != nil && obj.Parent() == pass.Pkg.Scope() {
			return true
		}
	}
	return false
}

type controlSnapshot struct {
	bufFreed      map[types.Object]bool
	bufInFlight   map[types.Object]bool
	closedHandles map[types.Object]bool
}

func (ft *funcTracker) snapshotControlState() controlSnapshot {
	snap := controlSnapshot{
		bufFreed:      make(map[types.Object]bool, len(ft.buffers)),
		bufInFlight:   make(map[types.Object]bool, len(ft.buffers)),
		closedHandles: make(map[types.Object]bool, len(ft.closedHandles)),
	}
	for k, bs := range ft.buffers {
		snap.bufFreed[k] = bs.freed
		snap.bufInFlight[k] = bs.inFlight
	}
	for k, v := range ft.closedHandles {
		snap.closedHandles[k] = v
	}
	return snap
}

func (ft *funcTracker) restoreControlState(snap controlSnapshot) {
	for k, bs := range ft.buffers {
		if freed, ok := snap.bufFreed[k]; ok {
			bs.freed = freed
		}
		if inFlight, ok := snap.bufInFlight[k]; ok {
			bs.inFlight = inFlight
		}
	}
	ft.closedHandles = make(map[types.Object]bool, len(snap.closedHandles))
	for k, v := range snap.closedHandles {
		ft.closedHandles[k] = v
	}
}

func blockTerminates(b *ast.BlockStmt) bool {
	if b == nil || len(b.List) == 0 {
		return false
	}
	switch last := b.List[len(b.List)-1].(type) {
	case *ast.ReturnStmt, *ast.BranchStmt:
		return true
	case *ast.ExprStmt:
		if call, ok := last.X.(*ast.CallExpr); ok {
			if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "panic" {
				return true
			}
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
				switch sel.Sel.Name {
				case "Fatal", "Fatalf", "FailNow", "Skip", "Skipf", "SkipNow":
					return true
				}
			}
		}
	}
	return false
}

func (ft *funcTracker) finalize() {
	// Missing Buffer.Free()
	for _, bs := range ft.buffers {
		if bs.freed || bs.deferred || bs.escaped {
			continue
		}
		// If the owning handle was closed in the same function, Close releases
		// all buffers of the handle; wait — we still want to flag missing Free()
		// unless the handle wasn't closed? Actually, Buffer.Free() is the explicit
		// contract even when Handle.Close() runs later. Let's check gusset/...
		// to see if any production or test code omits Free() when Close() runs.
		ft.pass.Reportf(bs.declPos, "missing Buffer.Free() for %s; call Free() or defer Free() to release Rust memory", bs.obj.Name())
	}

	// Uncollected Submit tickets
	for _, ts := range ft.tickets {
		if ts.collected || ts.escaped {
			continue
		}
		if !ft.reportedTicket[ts.declPos] {
			ft.reportedTicket[ts.declPos] = true
			ft.pass.Reportf(ts.declPos, "uncollected Submit ticket %s; call Wait, WaitBuffer, or Discard", ts.obj.Name())
		}
	}
}
