package analyzer

import (
	"strings"
	"testing"

	"pascc/internal/ast"
	"pascc/internal/diagnostics"
	"pascc/internal/generator"
	"pascc/internal/lexer"
	"pascc/internal/parser"
)

func compileSource(t *testing.T, source string) (string, []diagnostics.Diagnostic) {
	t.Helper()
	tokens, lexDiagnostics := lexer.NewLexer([]rune(source)).Tokenize()
	if lexDiagnostics != nil {
		t.Fatalf("lexer diagnostics: %v", lexDiagnostics)
	}
	tree, parseDiagnostics := (&parser.Parser{Tokens: tokens}).Parse()
	if len(parseDiagnostics) != 0 {
		t.Fatalf("parser diagnostics: %v", parseDiagnostics)
	}
	typed, ds := New().Analyze(tree.(*ast.MainFunction))
	if diagnostics.Summary(ds).AnyError() {
		return "", ds
	}
	generated, err := generator.NewGenerator().Gen(typed)
	if err != nil {
		t.Fatal(err)
	}
	return string(generated), ds
}

func TestFunctionsAreInstantiatedPerArgumentTypes(t *testing.T) {
	code, ds := compileSource(t, `Funcion Añadir(a, b)
	Escribir a + b
FinFuncion

Funcion r <- Doble(x)
	r <- x + x
FinFuncion

Algoritmo Test
	Añadir(2, 5)
	Añadir("Queme", "dice")
	Añadir(1, 3)
	Escribir Doble(21), Doble("ja")
FinAlgoritmo
`)
	if diagnostics.Summary(ds).AnyError() {
		t.Fatalf("unexpected errors: %v", ds)
	}
	for _, want := range []string{
		"func Añadir_Entero_Entero(a int32, b int32)",
		"func Añadir_Cadena_Cadena(a string, b string)",
		"func Doble_Entero(x int32) int32",
		"func Doble_Cadena(x string) string",
	} {
		if !strings.Contains(code, want) {
			t.Errorf("missing %q in:\n%s", want, code)
		}
	}
	if n := strings.Count(code, "func Añadir_Entero_Entero("); n != 1 {
		t.Errorf("Añadir_Entero_Entero emitted %d times", n)
	}
}

func TestSingleInstanceKeepsFunctionName(t *testing.T) {
	code, ds := compileSource(t, `Funcion r <- Fact(n)
	Si n <= 1 Entonces
		r <- 1
	SiNo
		r <- n * Fact(n - 1)
	FinSi
FinFuncion

Funcion Nunca(x)
	Escribir x
FinFuncion

Algoritmo Test
	Escribir Fact(5)
FinAlgoritmo
`)
	if diagnostics.Summary(ds).AnyError() {
		t.Fatalf("unexpected errors: %v", ds)
	}
	for _, want := range []string{"func Fact(n int32) int32", "func Nunca(x string)"} {
		if !strings.Contains(code, want) {
			t.Errorf("missing %q in:\n%s", want, code)
		}
	}
}

func TestInvalidInstanceIsReportedAtTheCall(t *testing.T) {
	_, ds := compileSource(t, `Funcion Añadir(a, b)
	Escribir a + b
FinFuncion

Algoritmo Test
	Añadir(2, 5)
	Añadir(3, "Hola")
FinAlgoritmo
`)
	var atCall bool
	for _, d := range ds {
		if d.Level == diagnostics.ERROR && d.Span.Start.Line == 7 {
			atCall = true
		}
	}
	if !atCall {
		t.Fatalf("expected an error at the Añadir(3, \"Hola\") call, got %v", ds)
	}
}
