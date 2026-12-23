package analyzers

import (
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"strings"

	"golang.org/x/tools/go/analysis"
)

var r6ExportsFlag string

// R6Analyzer is an optional static analyzer pass enforcing Gusset Rules R6 and R16:
//   - R6: Go pointers passed to C.<export> calls must remain ephemeral (not stored
//     into C memory, not retained in package-level globals across calls, and not
//     pointing to Go structs containing nested Go pointers).
//   - R16: unsafe.Slice views derived from Rust buffers (e.g. Buffer.Bytes() or
//     C.gusset_buf_alloc/C.gusset_take) must not escape their owning Buffer scope
//     (returned after Free/defer Free, stored in globals, sent on channels,
//     captured by goroutines, used after explicit Free, or converted via unsafe.String).
var R6Analyzer = &analysis.Analyzer{
	Name: "gussetr6",
	Doc:  "enforces static Gusset R6/R16 pointer lifetime and Rust buffer unsafe.Slice scope rules",
	Run:  runR6,
}

func init() {
	R6Analyzer.Flags.StringVar(&r6ExportsFlag, "exports", "", "path to exports.txt listing exported C symbols")
}

func runR6(pass *analysis.Pass) (any, error) {
	info, err := InspectCgo(pass)
	if err != nil {
		return nil, err
	}
	exportSet, _, err := resolveExports(r6ExportsFlag, info.PkgDir)
	if err != nil {
		return nil, err
	}

	// Identify package-level variables so we can detect escapes into globals.
	pkgVars := make(map[types.Object]bool)
	if pass.Pkg != nil && pass.Pkg.Scope() != nil {
		for _, name := range pass.Pkg.Scope().Names() {
			if obj, ok := pass.Pkg.Scope().Lookup(name).(*types.Var); ok {
				pkgVars[obj] = true
			}
		}
	}

	// Internal FFI constructors (Take, BufAlloc) return (id, slice, err) by design
	// so the root gusset package can wrap them in *Buffer.
	isInternalFFI := pass.Pkg != nil && (pass.Pkg.Name() == "ffi" || strings.HasSuffix(pass.Pkg.Path(), "/internal/ffi"))

	for _, f := range pass.Files {
		fname := filepath.Clean(pass.Fset.Position(f.Package).Filename)
		if CrossFreeAllowed(fname) {
			continue
		}
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			checkBlockR6R16(pass, fd.Body, exportSet, pkgVars, isInternalFFI)
		}
	}
	return nil, nil
}

func checkBlockR6R16(pass *analysis.Pass, body *ast.BlockStmt, exportSet map[string]bool, pkgVars map[types.Object]bool, isInternalFFI bool) {
	// --- Pass 1: Collect facts about variables in this function/closure scope ---
	// cMemPtrs: variables holding pointers returned by C calls (e.g. C.malloc, C.gusset_buf_alloc).
	cMemPtrs := make(map[types.Object]bool)
	// goPtrVars: variables holding a Go pointer (e.g. p := &x or p := unsafe.Pointer(&x)).
	goPtrVars := make(map[types.Object]bool)
	// bufViews: variables holding a []byte view derived from a Rust buffer, mapped to the owning buffer var (or nil if direct unsafe.Slice).
	bufViews := make(map[types.Object]types.Object)
	// freedBufs: buffer objects that have defer buf.Free() or buf.Free() in this scope.
	freedBufs := make(map[types.Object]bool)
	// explicitFreePos: earliest non-deferred top-level buf.Free() position per buffer object.
	explicitFreePos := make(map[types.Object]token.Pos)
	// cExportPtrUses: Go pointer objects passed to C.<export> calls, with their call positions.
	cExportPtrUses := make(map[types.Object][]token.Pos)
	// globalStoredObjs: objects stored into a package-level variable.
	globalStoredObjs := make(map[types.Object]token.Pos)
	// varAlias maps local temp vars (such as cmd/cgo's `_cgo0 := p`) back to their RHS expr.
	varAlias := make(map[types.Object]ast.Expr)
	// nestedFuncs collects nested FuncLit bodies (excluding deferred closures) to analyze in their own scope.
	var nestedFuncs []*ast.BlockStmt

	// Record explicit top-level buf.Free() calls in body.List (not inside defer, closures, or branches).
	for _, stmt := range body.List {
		switch s := stmt.(type) {
		case *ast.ExprStmt:
			if call, ok := s.X.(*ast.CallExpr); ok {
				if bufObj := matchBufferFreeCall(pass, call); bufObj != nil {
					freedBufs[bufObj] = true
					if prev, exists := explicitFreePos[bufObj]; !exists || call.Pos() < prev {
						explicitFreePos[bufObj] = call.Pos()
					}
				}
			}
		case *ast.AssignStmt:
			for _, rhs := range s.Rhs {
				if call, ok := rhs.(*ast.CallExpr); ok {
					if bufObj := matchBufferFreeCall(pass, call); bufObj != nil {
						freedBufs[bufObj] = true
						if prev, exists := explicitFreePos[bufObj]; !exists || call.Pos() < prev {
							explicitFreePos[bufObj] = call.Pos()
						}
					}
				}
			}
		}
	}

	// Inspect statements in this scope (without descending into nested FuncLit bodies).
	ast.Inspect(body, func(n ast.Node) bool {
		switch stmt := n.(type) {
		case *ast.DeferStmt:
			// Direct `defer buf.Free()` or `defer func() { buf.Free() }()`.
			if bufObj := matchBufferFreeCall(pass, stmt.Call); bufObj != nil {
				freedBufs[bufObj] = true
			} else if fl, ok := stmt.Call.Fun.(*ast.FuncLit); ok && fl.Body != nil {
				ast.Inspect(fl.Body, func(inner ast.Node) bool {
					if call, ok := inner.(*ast.CallExpr); ok {
						if bufObj := matchBufferFreeCall(pass, call); bufObj != nil {
							freedBufs[bufObj] = true
						}
					}
					return true
				})
			}
			return false
		case *ast.FuncLit:
			if isCgoWrapperFuncLit(stmt) {
				return true
			}
			if stmt.Body != nil {
				nestedFuncs = append(nestedFuncs, stmt.Body)
			}
			return false
		case *ast.ExprStmt:
			if call, ok := stmt.X.(*ast.CallExpr); ok {
				if bufObj := matchBufferFreeCall(pass, call); bufObj != nil {
					freedBufs[bufObj] = true
				}
			}
		case *ast.AssignStmt:
			// Check for buf.Free() on RHS (e.g. _ = buf.Free() or err := buf.Free()).
			for _, rhs := range stmt.Rhs {
				if call, ok := rhs.(*ast.CallExpr); ok {
					if bufObj := matchBufferFreeCall(pass, call); bufObj != nil {
						freedBufs[bufObj] = true
					}
				}
			}

			// Track assignments lhs = rhs.
			if len(stmt.Lhs) == len(stmt.Rhs) {
				for i := range stmt.Lhs {
					lhs, rhs := stmt.Lhs[i], stmt.Rhs[i]
					lhsObj := identObject(pass, lhs)

					// Check store into dereferenced C memory pointer: *cPtr = unsafe.Pointer(&x)
					if star, ok := lhs.(*ast.StarExpr); ok {
						if isDerivedFromCMem(pass, star.X, cMemPtrs) && isGoPointerExpr(pass, rhs, goPtrVars) {
							pass.Reportf(stmt.Pos(), "R6: storing Go pointer into C-allocated memory violates pointer lifetime rules")
						}
					}

					// Track global stores: globalVar = expr
					if lhsObj != nil && pkgVars[lhsObj] {
						if rhsObj := rootIdentObject(pass, rhs); rhsObj != nil {
							globalStoredObjs[rhsObj] = stmt.Pos()
						}
					}

					if lhsObj == nil {
						continue
					}
					varAlias[lhsObj] = rhs

					// Track C-allocated pointer variables.
					if isCCallExpr(pass, rhs) || isDerivedFromCMem(pass, rhs, cMemPtrs) {
						cMemPtrs[lhsObj] = true
					}
					// Track Go pointer variables.
					if isGoPointerExpr(pass, rhs, goPtrVars) {
						goPtrVars[lhsObj] = true
					}
					// Track Rust buffer views: view := buf.Bytes() or unsafe.Slice(cPtr, n)
					if bufObj := matchBufferBytesCall(pass, rhs); bufObj != nil {
						bufViews[lhsObj] = bufObj
					} else if !isInternalFFI && isUnsafeSliceFromC(pass, rhs, cMemPtrs) {
						bufViews[lhsObj] = nil
					} else if srcObj := rootIdentObject(pass, rhs); srcObj != nil {
						if owner, isView := bufViews[srcObj]; isView {
							bufViews[lhsObj] = owner
						}
					}
				}
			}
		case *ast.ValueSpec:
			for i, name := range stmt.Names {
				if i >= len(stmt.Values) {
					break
				}
				rhs := stmt.Values[i]
				lhsObj := identObject(pass, name)
				if lhsObj == nil {
					continue
				}
				if isCCallExpr(pass, rhs) || isDerivedFromCMem(pass, rhs, cMemPtrs) {
					cMemPtrs[lhsObj] = true
				}
				if isGoPointerExpr(pass, rhs, goPtrVars) {
					goPtrVars[lhsObj] = true
				}
				if bufObj := matchBufferBytesCall(pass, rhs); bufObj != nil {
					bufViews[lhsObj] = bufObj
				} else if !isInternalFFI && isUnsafeSliceFromC(pass, rhs, cMemPtrs) {
					bufViews[lhsObj] = nil
				} else if srcObj := rootIdentObject(pass, rhs); srcObj != nil {
					if owner, isView := bufViews[srcObj]; isView {
						bufViews[lhsObj] = owner
					}
				}
			}
		case *ast.CallExpr:
			// Check C.<export>(...) calls for R6 pointer-passing violations.
			if cName := cCallName(pass, stmt); cName != "" && exportSet[cName] {
				for _, arg := range stmt.Args {
					resolvedArg := resolveAliasExpr(pass, arg, varAlias)
					if isGoPointerExpr(pass, resolvedArg, goPtrVars) {
						if obj := rootIdentObject(pass, resolvedArg); obj != nil {
							cExportPtrUses[obj] = append(cExportPtrUses[obj], arg.Pos())
						}
						if hasNestedGoPointers(pass, resolvedArg) {
							pass.Reportf(arg.Pos(), "R6: passing Go pointer containing nested Go pointers to C.%s violates cgo pointer rules", cName)
						}
					}
				}
			}
			// Check unsafe.String(...) over a Rust buffer view or C memory pointer (R16).
			if isUnsafeStringCall(pass, stmt) && len(stmt.Args) >= 1 {
				arg0 := stmt.Args[0]
				if isDerivedFromBufView(pass, arg0, bufViews) || isDerivedFromCMem(pass, arg0, cMemPtrs) {
					pass.Reportf(stmt.Pos(), "R16: unsafe.String over Rust-owned buffer memory is undefined behavior; copy to a Go string instead")
				}
			}
		}
		return true
	})

	// --- Pass 2: Report R6 retained Go pointers passed to C.<export> ---
	for obj, positions := range cExportPtrUses {
		if storePos, stored := globalStoredObjs[obj]; stored {
			pass.Reportf(storePos, "R6: Go pointer %s passed to C export is retained in package-level variable across calls", obj.Name())
		}
		if len(positions) > 1 {
			// Passing the exact same Go pointer variable to multiple C.<export> calls
			// without re-copying risks cross-call retention if Rust retains it.
			// Note: skip if the object is a local stack C struct (e.g. &st, &cHeader).
			if !isCTypeVar(obj) {
				pass.Reportf(positions[1], "R6: Go pointer %s is passed across multiple C export calls; copy into a Rust Buffer or pin with runtime.Pinner", obj.Name())
			}
		}
	}

	// --- Pass 3: Report R16 escaping unsafe.Slice views derived from Rust buffers ---
	if len(bufViews) > 0 {
		// 3a. Escaping via package-level variable assignment when buffer is freed.
		for viewObj, owner := range bufViews {
			if storePos, stored := globalStoredObjs[viewObj]; stored {
				if owner == nil || freedBufs[owner] {
					pass.Reportf(storePos, "R16: Rust buffer slice view %s escapes into package-level variable past its owning Buffer scope", viewObj.Name())
				}
			}
		}

		// 3b. Escaping via return, channel send, or goroutine capture (without descending into nested FuncLit).
		ast.Inspect(body, func(n ast.Node) bool {
			switch stmt := n.(type) {
			case *ast.FuncLit:
				return false
			case *ast.ReturnStmt:
				for _, res := range stmt.Results {
					if viewObj, owner, ok := matchBufViewExpr(pass, res, bufViews); ok {
						if owner != nil && freedBufs[owner] {
							pass.Reportf(res.Pos(), "R16: Rust buffer slice view %s returned after Buffer.Free/defer Free; copy bytes before freeing", viewObj.Name())
						} else if owner == nil && !isInternalFFI {
							pass.Reportf(res.Pos(), "R16: unsafe.Slice view %s over Rust memory escapes function without owning Buffer", viewObj.Name())
						}
					}
				}
			case *ast.SendStmt:
				if viewObj, owner, ok := matchBufViewExpr(pass, stmt.Value, bufViews); ok {
					if owner == nil || freedBufs[owner] {
						pass.Reportf(stmt.Pos(), "R16: Rust buffer slice view %s sent over channel may outlive owning Buffer.Free", viewObj.Name())
					}
				}
			case *ast.GoStmt:
				// Only flag views declared in the outer scope (captured by the goroutine).
				ast.Inspect(stmt.Call, func(inner ast.Node) bool {
					id, ok := inner.(*ast.Ident)
					if !ok {
						return true
					}
					if obj := identObject(pass, id); obj != nil && obj.Pos() < stmt.Pos() {
						if owner, isView := bufViews[obj]; isView && (owner == nil || (owner.Pos() < stmt.Pos() && freedBufs[owner])) {
							pass.Reportf(id.Pos(), "R16: Rust buffer slice view %s captured by goroutine may outlive owning Buffer.Free", obj.Name())
							return false
						}
					}
					return true
				})
				return false
			}
			return true
		})

		// 3c. Use-after-free in the same top-level block: using view after explicit buf.Free().
		for _, stmt := range body.List {
			if _, isDefer := stmt.(*ast.DeferStmt); isDefer {
				continue
			}
			ast.Inspect(stmt, func(n ast.Node) bool {
				if _, isFuncLit := n.(*ast.FuncLit); isFuncLit {
					return false
				}
				id, ok := n.(*ast.Ident)
				if !ok {
					return true
				}
				obj := identObject(pass, id)
				if obj == nil {
					return true
				}
				owner, isView := bufViews[obj]
				if !isView || owner == nil {
					return true
				}
				if freePos, hasExplicit := explicitFreePos[owner]; hasExplicit && id.Pos() > freePos {
					pass.Reportf(id.Pos(), "R16: Rust buffer slice view %s used after explicit %s.Free()", obj.Name(), owner.Name())
					return false
				}
				return true
			})
		}
	}

	// Analyze nested function literals in their own independent scope.
	for _, nested := range nestedFuncs {
		checkBlockR6R16(pass, nested, exportSet, pkgVars, isInternalFFI)
	}
}

func isCgoWrapperFuncLit(fl *ast.FuncLit) bool {
	if fl == nil || fl.Body == nil {
		return false
	}
	found := false
	ast.Inspect(fl.Body, func(n ast.Node) bool {
		if found {
			return false
		}
		if id, ok := n.(*ast.Ident); ok {
			if strings.HasPrefix(id.Name, "_Cfunc_") || strings.HasPrefix(id.Name, "_C2func_") || strings.HasPrefix(id.Name, "_cgo") {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func resolveAliasExpr(pass *analysis.Pass, expr ast.Expr, varAlias map[types.Object]ast.Expr) ast.Expr {
	seen := make(map[types.Object]bool)
	cur := expr
	for {
		id, ok := cur.(*ast.Ident)
		if !ok {
			return cur
		}
		obj := identObject(pass, id)
		if obj == nil || seen[obj] {
			return cur
		}
		// Only unwrap synthetic cgo temps (e.g. _cgo0) or pure alias vars if the RHS
		// is an address-of / unsafe.Pointer expression, keeping named Go vars like `p` intact
		// when they are tracked in globalStoredObjs / cExportPtrUses.
		rhs, ok := varAlias[obj]
		if !ok {
			return cur
		}
		if strings.HasPrefix(obj.Name(), "_cgo") {
			seen[obj] = true
			cur = rhs
			continue
		}
		return cur
	}
}

func identObject(pass *analysis.Pass, expr ast.Expr) types.Object {
	id, ok := expr.(*ast.Ident)
	if !ok || pass.TypesInfo == nil {
		return nil
	}
	if obj := pass.TypesInfo.Defs[id]; obj != nil {
		return obj
	}
	return pass.TypesInfo.Uses[id]
}

func rootIdentObject(pass *analysis.Pass, expr ast.Expr) types.Object {
	for expr != nil {
		switch e := expr.(type) {
		case *ast.Ident:
			return identObject(pass, e)
		case *ast.ParenExpr:
			expr = e.X
		case *ast.SliceExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.UnaryExpr:
			if e.Op == token.AND || e.Op == token.MUL {
				expr = e.X
				continue
			}
			return nil
		case *ast.CallExpr:
			// Unwrap unsafe.Pointer(x) or type conversions like (*C.uint8_t)(x).
			if len(e.Args) == 1 && isConversionOrUnsafePtr(pass, e) {
				expr = e.Args[0]
				continue
			}
			return nil
		default:
			return nil
		}
	}
	return nil
}

func isConversionOrUnsafePtr(pass *analysis.Pass, call *ast.CallExpr) bool {
	if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
		if id, ok := sel.X.(*ast.Ident); ok && id.Name == "unsafe" && sel.Sel.Name == "Pointer" {
			return true
		}
	}
	if pass.TypesInfo != nil {
		if tv, ok := pass.TypesInfo.Types[call.Fun]; ok && tv.IsType() {
			return true
		}
	}
	return false
}

// isBufferType reports whether t is a Gusset Buffer type (has both Bytes() []byte and Free() error).
func isBufferType(t types.Type) bool {
	if t == nil {
		return false
	}
	ms := types.NewMethodSet(t)
	hasBytes, hasFree := false, false
	for i := 0; i < ms.Len(); i++ {
		name := ms.At(i).Obj().Name()
		if name == "Bytes" {
			hasBytes = true
		} else if name == "Free" {
			hasFree = true
		}
	}
	return hasBytes && hasFree
}

func matchBufferBytesCall(pass *analysis.Pass, expr ast.Expr) types.Object {
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return nil
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Bytes" {
		return nil
	}
	if pass.TypesInfo != nil {
		if t := pass.TypesInfo.TypeOf(sel.X); t != nil && isBufferType(t) {
			return rootIdentObject(pass, sel.X)
		}
	}
	return nil
}

func matchBufferFreeCall(pass *analysis.Pass, call *ast.CallExpr) types.Object {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Free" {
		return nil
	}
	if pass.TypesInfo != nil {
		if t := pass.TypesInfo.TypeOf(sel.X); t != nil && isBufferType(t) {
			return rootIdentObject(pass, sel.X)
		}
	}
	return nil
}

func matchBufViewExpr(pass *analysis.Pass, expr ast.Expr, bufViews map[types.Object]types.Object) (types.Object, types.Object, bool) {
	// Indexing into a slice (e.g. view[0]) yields a scalar byte, not an escaping slice view.
	if _, isIndex := expr.(*ast.IndexExpr); isIndex {
		return nil, nil, false
	}
	if obj := rootIdentObject(pass, expr); obj != nil {
		if owner, ok := bufViews[obj]; ok {
			return obj, owner, true
		}
	}
	if bufObj := matchBufferBytesCall(pass, expr); bufObj != nil {
		return bufObj, bufObj, true
	}
	return nil, nil, false
}

func isDerivedFromBufView(pass *analysis.Pass, expr ast.Expr, bufViews map[types.Object]types.Object) bool {
	if obj := rootIdentObject(pass, expr); obj != nil {
		if _, ok := bufViews[obj]; ok {
			return true
		}
	}
	if matchBufferBytesCall(pass, expr) != nil {
		return true
	}
	return false
}

func cCallName(pass *analysis.Pass, call *ast.CallExpr) string {
	funExpr := call.Fun
	for {
		p, ok := funExpr.(*ast.ParenExpr)
		if !ok {
			break
		}
		funExpr = p.X
	}
	switch fun := funExpr.(type) {
	case *ast.SelectorExpr:
		if id, ok := fun.X.(*ast.Ident); ok && id.Name == "C" {
			if pass.TypesInfo != nil {
				if obj := pass.TypesInfo.Uses[id]; obj != nil {
					if _, isPkg := obj.(*types.PkgName); !isPkg {
						return ""
					}
				}
			}
			return fun.Sel.Name
		}
	case *ast.Ident:
		if strings.HasPrefix(fun.Name, "_Cfunc_") {
			return strings.TrimPrefix(fun.Name, "_Cfunc_")
		}
		if strings.HasPrefix(fun.Name, "_C2func_") {
			return strings.TrimPrefix(fun.Name, "_C2func_")
		}
	}
	return ""
}

func isCCallExpr(pass *analysis.Pass, expr ast.Expr) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return false
	}
	return cCallName(pass, call) != ""
}

func isDerivedFromCMem(pass *analysis.Pass, expr ast.Expr, cMemPtrs map[types.Object]bool) bool {
	if isCCallExpr(pass, expr) {
		return true
	}
	if obj := rootIdentObject(pass, expr); obj != nil && cMemPtrs[obj] {
		return true
	}
	return false
}

func isUnsafeSliceFromC(pass *analysis.Pass, expr ast.Expr, cMemPtrs map[types.Object]bool) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) < 1 {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Slice" {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	if !ok || id.Name != "unsafe" {
		return false
	}
	return isDerivedFromCMem(pass, call.Args[0], cMemPtrs)
}

func isUnsafeStringCall(pass *analysis.Pass, call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "String" {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == "unsafe"
}

func isGoPointerExpr(pass *analysis.Pass, expr ast.Expr, goPtrVars map[types.Object]bool) bool {
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return isGoPointerExpr(pass, e.X, goPtrVars)
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			return true
		}
	case *ast.CallExpr:
		if len(e.Args) == 1 && isConversionOrUnsafePtr(pass, e) {
			return isGoPointerExpr(pass, e.Args[0], goPtrVars)
		}
		// new(T) returns a Go pointer.
		if id, ok := e.Fun.(*ast.Ident); ok && id.Name == "new" {
			return true
		}
	case *ast.Ident:
		if obj := identObject(pass, e); obj != nil && goPtrVars[obj] {
			return true
		}
	}
	return false
}

// isCTypeVar reports whether obj's type is a cgo C-generated type (e.g. C.FfiStatus, C.CallHeader).
func isCTypeVar(obj types.Object) bool {
	if obj == nil || obj.Type() == nil {
		return false
	}
	t := obj.Type()
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	s := t.String()
	return strings.Contains(s, "._Ctype_") || strings.HasPrefix(s, "C.")
}

// hasNestedGoPointers reports whether expr passes a pointer to a Go struct/slice/array
// whose element type itself contains Go pointers (violating cgo's pointer passing rules).
func hasNestedGoPointers(pass *analysis.Pass, expr ast.Expr) bool {
	if pass.TypesInfo == nil {
		return false
	}
	// Peel off unsafe.Pointer(...) and type conversions to inspect the original Go pointer.
	cur := expr
	for cur != nil {
		switch e := cur.(type) {
		case *ast.ParenExpr:
			cur = e.X
		case *ast.CallExpr:
			if len(e.Args) == 1 && isConversionOrUnsafePtr(pass, e) {
				cur = e.Args[0]
				continue
			}
			return false
		case *ast.UnaryExpr:
			if e.Op == token.AND {
				t := pass.TypesInfo.TypeOf(e.X)
				return typeContainsGoPointer(t, make(map[types.Type]bool))
			}
			return false
		default:
			t := pass.TypesInfo.TypeOf(cur)
			if p, ok := t.(*types.Pointer); ok {
				return typeContainsGoPointer(p.Elem(), make(map[types.Type]bool))
			}
			return false
		}
	}
	return false
}

func typeContainsGoPointer(t types.Type, seen map[types.Type]bool) bool {
	if t == nil {
		return false
	}
	if seen[t] {
		return false
	}
	seen[t] = true
	switch u := t.Underlying().(type) {
	case *types.Pointer:
		// A pointer field to a C type is still a Go-typed pointer if not unsafe.Pointer,
		// but skip C-generated structs like C.FfiStatus.
		if strings.Contains(t.String(), "._Ctype_") {
			return false
		}
		return true
	case *types.Slice, *types.Map, *types.Chan, *types.Signature, *types.Interface:
		return true
	case *types.Basic:
		return u.Kind() == types.String
	case *types.Array:
		return typeContainsGoPointer(u.Elem(), seen)
	case *types.Struct:
		if strings.Contains(t.String(), "._Ctype_") {
			return false
		}
		for i := 0; i < u.NumFields(); i++ {
			if typeContainsGoPointer(u.Field(i).Type(), seen) {
				return true
			}
		}
	}
	return false
}
