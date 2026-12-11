package main

import (
	"bytes"
	"go/ast"
	"go/format"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"strconv"
)

var operatorNames = []string{"boundary", "cond_negate", "return_value", "stmt_delete"}

var comparisonFlip = map[token.Token]token.Token{
	token.EQL: token.NEQ,
	token.NEQ: token.EQL,
	token.LSS: token.GEQ,
	token.GEQ: token.LSS,
	token.GTR: token.LEQ,
	token.LEQ: token.GTR,
}

var logicFlip = map[token.Token]token.Token{token.LAND: token.LOR, token.LOR: token.LAND}

type sourceFile struct {
	path string
	fset *token.FileSet
	file *ast.File
	orig []byte
}

func parseSource(path string) (*sourceFile, error) {
	orig, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, orig, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	return &sourceFile{path: path, fset: fset, file: file, orig: orig}, nil
}

func (s *sourceFile) render() ([]byte, error) {
	var buf bytes.Buffer
	if err := printer.Fprint(&buf, s.fset, s.file); err != nil {
		return nil, err
	}
	return format.Source(buf.Bytes())
}

type candidate struct {
	op    string
	desc  string
	line  int
	apply func()
	undo  func()
}

func (s *sourceFile) candidates() []*candidate {
	var out []*candidate
	line := func(n ast.Node) int { return s.fset.Position(n.Pos()).Line }
	ast.Inspect(s.file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.BinaryExpr:
			if flipped, ok := comparisonFlip[node.Op]; ok {
				bin, from := node, node.Op
				out = append(out, &candidate{
					op:    "cond_negate",
					desc:  from.String() + " → " + flipped.String(),
					line:  line(bin),
					apply: func() { bin.Op = flipped },
					undo:  func() { bin.Op = from },
				})
			}
			if flipped, ok := logicFlip[node.Op]; ok {
				bin, from := node, node.Op
				out = append(out, &candidate{
					op:    "cond_negate",
					desc:  from.String() + " → " + flipped.String(),
					line:  line(bin),
					apply: func() { bin.Op = flipped },
					undo:  func() { bin.Op = from },
				})
			}
			if _, ok := comparisonFlip[node.Op]; ok {
				out = append(out, shiftLiterals(node, line(node))...)
			}
		case *ast.ReturnStmt:
			if len(node.Results) != 1 {
				break
			}
			switch expr := node.Results[0].(type) {
			case *ast.Ident:
				if expr.Name != "true" && expr.Name != "false" {
					break
				}
				id, from := expr, expr.Name
				to := "true"
				if from == "true" {
					to = "false"
				}
				out = append(out, &candidate{
					op:    "return_value",
					desc:  "return " + from + " → return " + to,
					line:  line(id),
					apply: func() { id.Name = to },
					undo:  func() { id.Name = from },
				})
			case *ast.BasicLit:
				if expr.Kind != token.INT {
					break
				}
				lit, from := expr, expr.Value
				to := shiftInt(from)
				if to == "" {
					break
				}
				out = append(out, &candidate{
					op:    "return_value",
					desc:  "return " + from + " → return " + to,
					line:  line(lit),
					apply: func() { lit.Value = to },
					undo:  func() { lit.Value = from },
				})
			}
		case *ast.BlockStmt:
			for i, stmt := range node.List {
				switch stmt.(type) {
				case *ast.ExprStmt, *ast.AssignStmt, *ast.IncDecStmt:
					block, idx, old := node, i, stmt
					out = append(out, &candidate{
						op:    "stmt_delete",
						desc:  "删除第 " + strconv.Itoa(line(stmt)) + " 行的语句",
						line:  line(stmt),
						apply: func() { block.List[idx] = &ast.EmptyStmt{Implicit: true} },
						undo:  func() { block.List[idx] = old },
					})
				}
			}
		}
		return true
	})
	return out
}

func shiftLiterals(bin *ast.BinaryExpr, l int) []*candidate {
	var out []*candidate
	for _, side := range []ast.Expr{bin.X, bin.Y} {
		lit, ok := side.(*ast.BasicLit)
		if !ok || lit.Kind != token.INT {
			continue
		}
		from := lit.Value
		to := shiftInt(from)
		if to == "" {
			continue
		}
		node := lit
		out = append(out, &candidate{
			op:    "boundary",
			desc:  from + " → " + to,
			line:  l,
			apply: func() { node.Value = to },
			undo:  func() { node.Value = from },
		})
	}
	return out
}

func shiftInt(value string) string {
	n, err := strconv.ParseInt(value, 0, 64)
	if err != nil {
		return ""
	}
	return strconv.FormatInt(n+1, 10)
}
