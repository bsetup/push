package channel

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

// Критерий готовности шага 2 требует зафиксировать постоянное время сравнения
// (FR-07, NFR-19) статически: подписи сравниваются только через hmac.Equal.
// Тест разбирает исходники пакета в синтаксическое дерево, чтобы
// «оптимизация» сравнения упала здесь, а не дожидалась ревью:
//
//   - == и != допустимы, только если одна сторона — литерал, nil, составной
//     литерал (ID{}) или len/cap: проверка на пустоту и длину — не сравнение
//     подписей, а сравнение двух вычисленных строк или срезов — сравнение;
//   - switch с выражением допустим только с литералами в case — иначе это то
//     же ==;
//   - функции сравнения не за постоянное время запрещены по имени.
//
// Регулярка по слову «sig», которой это проверялось до шага 24, обходилась
// переименованием переменной (аудит П11-12, саботаж S03).
func TestSignatureComparisonIsConstantTime(t *testing.T) {
	files := packageFiles(t)
	require.NotEmptyf(t, files, "исходники пакета должны находиться рядом с тестом")

	forbidden := map[string]bool{
		"bytes.Equal": true, "bytes.Compare": true, "strings.Compare": true, "strings.EqualFold": true,
		"reflect.DeepEqual": true, "slices.Equal": true, "slices.Compare": true,
	}
	hmacEqualSeen := false
	for _, f := range files {
		ast.Inspect(f.syntax, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				name := calleeName(n)
				hmacEqualSeen = hmacEqualSeen || name == "hmac.Equal"
				if forbidden[name] {
					t.Errorf("%s: %s сравнивает не за постоянное время (NFR-19)", f.position(n), name)
				}
			case *ast.BinaryExpr:
				if (n.Op == token.EQL || n.Op == token.NEQ) && !trivialOperand(n.X) && !trivialOperand(n.Y) {
					t.Errorf("%s: сравнение %s двух вычисленных значений запрещено (NFR-19): подписи — только hmac.Equal",
						f.position(n), n.Op)
				}
			case *ast.SwitchStmt:
				if n.Tag == nil {
					return true
				}
				for _, stmt := range n.Body.List {
					clause, ok := stmt.(*ast.CaseClause)
					if !ok {
						t.Errorf("%s: тело switch состоит из case-веток, а не %T", f.position(stmt), stmt)
						continue
					}
					for _, v := range clause.List {
						if !trivialOperand(v) {
							t.Errorf("%s: case с вычисленным значением — то же сравнение == (NFR-19)", f.position(v))
						}
					}
				}
			}
			return true
		})
	}
	assert.Truef(t, hmacEqualSeen, "в пакете обязано существовать сравнение через hmac.Equal")
}

// trivialOperand — сторона сравнения, с которой == не сравнивает подписи:
// литерал, nil, составной литерал или длина.
func trivialOperand(e ast.Expr) bool {
	switch e := e.(type) {
	case *ast.BasicLit, *ast.CompositeLit:
		return true
	case *ast.Ident:
		return e.Name == "nil" || e.Name == "true" || e.Name == "false"
	case *ast.ParenExpr:
		return trivialOperand(e.X)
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

type sourceFile struct {
	fset   *token.FileSet
	syntax *ast.File
}

func (f sourceFile) position(n ast.Node) string { return f.fset.Position(n.Pos()).String() }

// packageFiles — разобранные исходники пакета без тестов.
func packageFiles(t *testing.T) []sourceFile {
	t.Helper()
	paths, err := filepath.Glob("*.go")
	require.NoError(t, err)

	fset := token.NewFileSet()
	var files []sourceFile
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, p, nil, 0)
		require.NoErrorf(t, err, "исходник %s обязан разбираться", p)
		files = append(files, sourceFile{fset: fset, syntax: f})
	}
	return files
}

// Секреты не попадают в тексты ошибок (NFR-22), а приватный идентификатор
// канала — эквивалент права на чтение, поэтому и он в ошибках запрещён.
func TestErrorsCarryNeitherKeyNorChannelIDs(t *testing.T) {
	_, err := NewVerifier("md5", []byte(labKey))
	require.Error(t, err)
	assert.NotContainsf(t, err.Error(), labKey, "ключ подписи не должен попадать в ошибку конструктора")

	for _, raw := range []string{
		labPriv,
		labPriv + "." + strings.Repeat("0", 40),
		labPriv + ":" + labPub,
		strings.ToUpper(labPriv),
	} {
		_, err := labVerifier(t).ParseChannelID(raw, true)
		require.Errorf(t, err, "вход %q обязан отвергаться", raw)
		text := err.Error()
		assert.NotContainsf(t, text, labKey, "ключ подписи не должен попадать в ошибку разбора")
		assert.NotContainsf(t, text, labPriv, "приватный идентификатор канала не должен попадать в ошибку")
		assert.NotContainsf(t, text, strings.ToUpper(labPriv), "идентификатор в любом регистре не должен попадать в ошибку")
		assert.NotContainsf(t, text, labPub, "публичный идентификатор канала не должен попадать в ошибку")
	}
}
