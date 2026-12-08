package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strings"
)

// prune 删除生成代码中的 *DefaultResponse 类型及其方法，并摘掉随之失效的 import。
//
// 这些类型是 spec 里 default response（也就是错误响应）的 union 包装，本 SDK
// 不用它们——错误由 error.go 解析成 *Error。留着它们的唯一后果是 12 处
// runtime.JSONMerge 调用，把 go-jsonmerge、uuid 一并拖进依赖树。支付 SDK 的
// 依赖面就是攻击面，为一段死代码扩大它不划算，所以在这里剪掉，让本 SDK 只依赖
// 标准库。
//
// 万一将来某个在用的类型引用了被删的类型，编译会立刻失败——这正是想要的：
// 剪枝出了错要当场知道，而不是留一个静悄悄的错误产物。
func prune(f *ast.File, fset *token.FileSet, src []byte) ([]byte, int, error) {
	var cuts []span
	removed := 0

	cut := func(node ast.Node, doc *ast.CommentGroup) {
		start := node.Pos()
		if doc != nil {
			start = doc.Pos()
		}
		cuts = append(cuts, span{start: fset.Position(start).Offset, end: fset.Position(node.End()).Offset})
	}

	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if isDeadMethod(d) {
				cut(d, d.Doc)
				removed++
			}
		case *ast.GenDecl:
			dead, err := deadTypes(d, fset)
			if err != nil {
				return nil, 0, err
			}
			if dead > 0 {
				cut(d, d.Doc)
				removed += dead
			}
		default:
		}
	}

	out, err := dropUnusedImports(applyCuts(src, cuts))
	if err != nil {
		return nil, 0, err
	}
	return out, removed, nil
}

// span 是源码中待删除的一段字节区间 [start, end)。
type span struct{ start, end int }

// isDead 报告类型名是否属于要剪掉的 DefaultResponse 包装。
func isDead(name string) bool { return strings.HasSuffix(name, "DefaultResponse") }

// isDeadMethod 报告 d 是否为待删类型上的方法。
func isDeadMethod(d *ast.FuncDecl) bool {
	if d.Recv == nil || len(d.Recv.List) == 0 {
		return false
	}
	typ := d.Recv.List[0].Type
	if star, ok := typ.(*ast.StarExpr); ok {
		typ = star.X
	}
	ident, ok := typ.(*ast.Ident)
	return ok && isDead(ident.Name)
}

// deadTypes 返回 type 声明块中待删类型的个数，非 type 块返回 0。
//
// 生成的代码里类型各自成块，整块删除即可；真出现混合块就报错，
// 而不是删掉一半留下语法残骸。
func deadTypes(d *ast.GenDecl, fset *token.FileSet) (int, error) {
	if d.Tok != token.TYPE {
		return 0, nil
	}
	dead, live := 0, 0
	for _, spec := range d.Specs {
		if ts, ok := spec.(*ast.TypeSpec); ok && isDead(ts.Name.Name) {
			dead++
		} else {
			live++
		}
	}
	if dead > 0 && live > 0 {
		return 0, fmt.Errorf("%s: 待删类型与保留类型同处一个声明块，剪枝逻辑需要修订",
			fset.Position(d.Pos()))
	}
	return dead, nil
}

// applyCuts 从后往前删掉各区间，避免前面的删除让后面的偏移失效。
func applyCuts(src []byte, cuts []span) []byte {
	sort.Slice(cuts, func(i, j int) bool { return cuts[i].start > cuts[j].start })
	for _, c := range cuts {
		src = append(src[:c.start:c.start], src[c.end:]...)
	}
	return src
}

// dropUnusedImports 摘掉剪枝后不再被引用的 import。
//
// 不硬编码包名：删掉 DefaultResponse 之后失效的恰好是 runtime 和 encoding/json，
// 但白名单一变，失效的集合也会变，所以这里照着剩下的代码实际用了什么来判断。
func dropUnusedImports(src []byte) ([]byte, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "", src, parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("重新解析剪枝结果: %w", err)
	}

	used := usedQualifiers(f)
	var cuts []span
	for _, decl := range f.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.IMPORT {
			continue
		}
		var dead []span
		for _, spec := range gen.Specs {
			imp, isImport := spec.(*ast.ImportSpec)
			if isImport && !used[importName(imp)] {
				dead = append(dead, span{start: fset.Position(imp.Pos()).Offset, end: fset.Position(imp.End()).Offset})
			}
		}
		// import 块被清空时连块一起删，免得留下一个空的 import ()。
		if len(dead) == len(gen.Specs) {
			dead = []span{{start: fset.Position(gen.Pos()).Offset, end: fset.Position(gen.End()).Offset}}
		}
		cuts = append(cuts, dead...)
	}

	return applyCuts(src, cuts), nil
}

// usedQualifiers 收集代码里以 X.Sel 形式出现的所有 X，即实际被引用的包名。
func usedQualifiers(f *ast.File) map[string]bool {
	used := map[string]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			if ident, isIdent := sel.X.(*ast.Ident); isIdent {
				used[ident.Name] = true
			}
		}
		return true
	})
	return used
}

// importName 返回 import 在代码里使用的包名：有别名用别名，否则取路径末段。
func importName(imp *ast.ImportSpec) string {
	if imp.Name != nil {
		return imp.Name.Name
	}
	name := strings.Trim(imp.Path.Value, `"`)
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	return name
}

// writeFile 写出生成的源码文件。已存在的文件保留原有权限，0600 只作用于新建文件。
func writeFile(path string, data []byte) error { return os.WriteFile(path, data, 0o600) }
