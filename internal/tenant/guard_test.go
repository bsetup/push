package tenant

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Постоянное время сравнения секрета публикации (NFR-19, ADR-0075, п. 10)
// проверяется статически, как у подписей каналов
// (internal/channel.TestSignatureComparisonIsConstantTime): тест разбирает
// publish.go в синтаксическое дерево, и «оптимизация» сравнения падает здесь,
// не дожидаясь ревью. Тест убивает мутанта
// S06-publish-guard-bypass-array-compare.
//
//   - == и != допустимы, только если одна сторона — литерал, nil, составной
//     литерал, len/cap или константа пакетов tenant и config: сравнение со
//     способом защиты или причиной отказа секретов не сравнивает, а из двух
//     вычисленных значений любое может быть секретом, и такое сравнение
//     запрещено;
//   - switch с выражением допустим только с такими же значениями в case;
//   - функции сравнения не за постоянное время запрещены по имени;
//   - секрет сравнивается subtle.ConstantTimeCompare над sha256.Sum256 обоих
//     значений: длина секрета переменная, и сравнение самих значений
//     выдавало бы её временем ответа.
func TestPublishSecretComparisonIsConstantTime(t *testing.T) {
	consts := declaredConstants(t, ".", "")
	for name := range declaredConstants(t, filepath.Join("..", "config"), "config.") {
		consts[name] = true
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "publish.go", nil, 0)
	require.NoErrorf(t, err, "publish.go обязан разбираться")
	trivial := func(e ast.Expr) bool { return trivialOperand(e, consts) }
	at := func(n ast.Node) string { return fset.Position(n.Pos()).String() }

	forbidden := map[string]bool{
		"bytes.Equal": true, "bytes.Compare": true, "strings.Compare": true, "strings.EqualFold": true,
		"reflect.DeepEqual": true, "slices.Equal": true, "slices.Compare": true,
	}
	seen := map[string]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			name := calleeName(n)
			seen[name] = true
			if forbidden[name] {
				t.Errorf("%s: %s сравнивает не за постоянное время (NFR-19)", at(n), name)
			}
		case *ast.BinaryExpr:
			if (n.Op == token.EQL || n.Op == token.NEQ) && !trivial(n.X) && !trivial(n.Y) {
				t.Errorf("%s: сравнение %s двух вычисленных значений запрещено (NFR-19): секреты — только "+
					"subtle.ConstantTimeCompare над SHA-256", at(n), n.Op)
			}
		case *ast.SwitchStmt:
			if n.Tag == nil {
				return true
			}
			for _, stmt := range n.Body.List {
				clause, ok := stmt.(*ast.CaseClause)
				if !ok {
					t.Errorf("%s: тело switch состоит из case-веток, а не %T", at(stmt), stmt)
					continue
				}
				for _, v := range clause.List {
					if !trivial(v) {
						t.Errorf("%s: case с вычисленным значением — то же сравнение == (NFR-19)", at(v))
					}
				}
			}
		}
		return true
	})
	assert.Truef(t, seen["subtle.ConstantTimeCompare"], "секрет обязан сравниваться subtle.ConstantTimeCompare")
	assert.Truef(t, seen["sha256.Sum256"], "сравниваются SHA-256 значений, а не сами значения переменной длины")
}

// trivialOperand — сторона сравнения, с которой == не сравнивает секреты:
// литерал, nil, true/false, составной литерал, длина или объявленная
// константа.
func trivialOperand(e ast.Expr, consts map[string]bool) bool {
	switch e := e.(type) {
	case *ast.BasicLit, *ast.CompositeLit:
		return true
	case *ast.Ident:
		return e.Name == "nil" || e.Name == "true" || e.Name == "false" || consts[e.Name]
	case *ast.SelectorExpr:
		pkg, ok := e.X.(*ast.Ident)
		return ok && consts[pkg.Name+"."+e.Sel.Name]
	case *ast.ParenExpr:
		return trivialOperand(e.X, consts)
	case *ast.CallExpr:
		name := calleeName(e)
		return name == "len" || name == "cap"
	}
	return false
}

// calleeName — имя вызываемой функции: «len» или «пакет.Функция».
func calleeName(call *ast.CallExpr) string {
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		return fn.Name
	case *ast.SelectorExpr:
		if pkg, ok := fn.X.(*ast.Ident); ok {
			return pkg.Name + "." + fn.Sel.Name
		}
	}
	return ""
}

// declaredConstants — имена констант, объявленных исходниками каталога dir
// без тестов, с приставкой prefix. Константа не бывает секретом запроса, и
// сравнение с ней — не сравнение двух вычисленных значений.
func declaredConstants(t *testing.T, dir, prefix string) map[string]bool {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
	require.NoErrorf(t, err, "исходники каталога %s", dir)
	require.NotEmptyf(t, paths, "в каталоге %s обязаны быть исходники", dir)

	fset := token.NewFileSet()
	consts := map[string]bool{}
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, p, nil, 0)
		require.NoErrorf(t, err, "исходник %s обязан разбираться", p)
		for _, decl := range f.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				values, ok := spec.(*ast.ValueSpec)
				require.Truef(t, ok, "%s: в объявлении const — %T, а не значения", p, spec)
				for _, name := range values.Names {
					consts[prefix+name.Name] = true
				}
			}
		}
	}
	return consts
}
