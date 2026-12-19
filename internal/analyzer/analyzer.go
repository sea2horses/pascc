package analyzer

import (
	"pascc/internal/ast"
	tast "pascc/internal/ast_typed"
	"pascc/internal/diagnostics"
	"pascc/internal/i18n"
	"pascc/internal/semantic"
)

type Analyzer struct {
	scope          *semantic.Scope
	type_table     *semantic.TypeTable
	readInferences []*semantic.InferType
	implicit       []*semantic.Symbol
	dimensioned    []*semantic.Symbol
	currentReturn  *semantic.Symbol
	implicitScope  *semantic.Scope
	// globalScope holds builtins and the program's functions; the main
	// algorithm and every function body get their own scope under it.
	globalScope  *semantic.Scope
	generics     map[*semantic.Symbol]*genericFunction
	genericOrder []*genericFunction
	// IndexBase is the requested array base; IndexBaseAuto deduces it.
	IndexBase IndexBase
	// Implicit numeric variables are typed by their first assignment. When a
	// later assignment stores a real into one, it is widened to real and the
	// program is analyzed again (see widen.go).
	widened         map[string]bool
	implicitKeys    map[*semantic.Symbol]string
	currentFunction string
	diagnostics.DiagnosticEmitter
}

func New() *Analyzer {
	/* Make base scope */
	return &Analyzer{scope: semantic.NewScope(nil), DiagnosticEmitter: diagnostics.NewDiagnosticEmitter()}
}

func (a *Analyzer) analyzeOnce(program *ast.MainFunction) (*tast.MainFunction, []diagnostics.Diagnostic) {
	a.implicitKeys = map[*semantic.Symbol]string{}
	a.currentFunction = ""
	a.scope = semantic.NewScope(nil)
	a.type_table = semantic.NewTypeTable()
	a.readInferences = nil
	a.implicit = nil
	a.dimensioned = nil
	a.generics = map[*semantic.Symbol]*genericFunction{}
	a.genericOrder = nil
	a.DiagnosticEmitter = diagnostics.NewDiagnosticEmitter()

	a.scope.Declare(
		&semantic.Symbol{
			Name:     program.Name,
			Kind:     semantic.SymbolFunction,
			Type:     semantic.Void_T{},
			Mutable:  false,
			Declared: program.Span,
		},
	)

	/* Builtins */
	a.declare_builtins()
	a.declareFunctions(program.Functions)
	a.globalScope = a.scope
	a.scope = semantic.NewScope(a.globalScope)
	a.implicitScope = a.scope

	// Functions are instantiated by the calls that reach them (see
	// overload.go). One nobody calls is still analyzed, with its parameters
	// left to inference; going last to first reaches callers before callees.
	statements := a.analyze_statement_block(program.Stmts)
	mainImplicit := a.implicit
	a.implicit = nil
	for i := len(a.genericOrder) - 1; i >= 0; i-- {
		if generic := a.genericOrder[i]; len(generic.instances) == 0 {
			a.instantiate(generic, nil)
		}
	}
	typedFunctions := a.finalizeFunctions()
	for _, infer := range a.readInferences {
		if infer.Resolved == nil {
			infer.Resolved = semantic.String_T{}
		}
	}
	// Arrays whose element type is still unconstrained need a concrete fallback
	// before declarations and dimensions are handed to the Go generator.
	for _, symbol := range a.dimensioned {
		if array, ok := semantic.Resolve(symbol.Type).(semantic.ArrayType); ok {
			if infer, ok := semantic.Resolve(array.Elem).(*semantic.InferType); ok && infer.Resolved == nil {
				infer.Resolved = semantic.String_T{}
			}
		}
	}
	implicitDeclarations := a.implicitDeclarations(mainImplicit, true)
	statements = append(implicitDeclarations, statements...)

	main := &tast.MainFunction{
		NodeInfo:  program.NodeInfo,
		Name:      program.Name,
		Stmts:     statements,
		Functions: typedFunctions,
	}
	main.IndexBase = a.resolveIndexBase(main).Offset()

	return main, a.Diagnostics()
}

// analyze_function analyzes one instance of function, typed by symbol. It can
// run in the middle of analyzing a caller, so it restores the caller's state.
func (a *Analyzer) analyze_function(function *ast.Function, symbol *semantic.Symbol) *tast.Function {
	fnType := semantic.Resolve(symbol.Type).(semantic.FunctionType)
	previousScope := a.scope
	previousImplicitScope := a.implicitScope
	previousImplicit := a.implicit
	previousReturn := a.currentReturn
	previousFunction := a.currentFunction
	a.currentFunction = semantic.NormalizeName(function.Name)
	defer func() { a.currentFunction = previousFunction }()
	functionScope := semantic.NewScope(a.globalScope)
	a.scope = functionScope
	a.implicitScope = functionScope
	a.implicit = nil
	if function.HasReturn {
		returnSymbol := &semantic.Symbol{
			Name:     function.ReturnVariable,
			Kind:     semantic.SymbolVariable,
			Type:     fnType.Return,
			Declared: function.NodeSpan(),
			Mutable:  true,
		}
		functionScope.Declare(returnSymbol)
		a.implicit = append(a.implicit, returnSymbol)
		a.currentReturn = returnSymbol
	} else {
		a.currentReturn = nil
	}

	parameters := make([]*semantic.Symbol, len(function.Arguments))
	for i, name := range function.Arguments {
		parameter := &semantic.Symbol{
			Name:        name,
			Kind:        semantic.SymbolParameter,
			Type:        fnType.Params[i],
			Declared:    function.NodeSpan(),
			Mutable:     true,
			ByReference: i < len(function.ByReference) && function.ByReference[i],
		}
		if !functionScope.Declare(parameter) {
			a.errorf(function.NodeSpan(), i18n.DuplicateParameter, name)
		}
		parameters[i] = parameter
	}

	statements := make([]tast.Stmt, 0, len(function.Stmts))
	for _, statement := range function.Stmts {
		if typed := a.analyze_statement(statement); typed != nil {
			statements = append(statements, typed...)
		}
	}

	var returnValue tast.TypedExpr
	if function.HasReturn {
		returnNode := &ast.Variable{NodeInfo: function.NodeInfo, Name: function.ReturnVariable}
		returnValue = a.analyze_variable(returnNode)
		var ok bool
		returnValue, ok = coerce_to(returnValue, fnType.Return)
		if !ok {
			a.errorf(function.NodeSpan(), i18n.IncompatibleReturn, function.Name)
			returnValue = &tast.ErrorExpr{NodeInfo: function.NodeInfo}
		}
	}
	implicitSymbols := a.implicit
	a.implicit = previousImplicit
	a.scope = previousScope
	a.implicitScope = previousImplicitScope
	a.currentReturn = previousReturn

	return &tast.Function{
		NodeInfo:        function.NodeInfo,
		Name:            function.Name,
		Parameters:      parameters,
		Return:          returnValue,
		HasReturn:       function.HasReturn,
		Stmts:           statements,
		ImplicitSymbols: implicitSymbols,
	}
}

func (a *Analyzer) implicitDeclarations(symbols []*semantic.Symbol, defaultString bool) []tast.Stmt {
	declarations := make([]tast.Stmt, 0, len(symbols))
	for _, symbol := range symbols {
		if infer, ok := semantic.Resolve(symbol.Type).(*semantic.InferType); ok && infer.Resolved == nil {
			if defaultString {
				infer.Resolved = semantic.String_T{}
			}
		}
		declarations = append(declarations, &tast.Declaration{
			NodeInfo: ast.NodeInfo{Span: symbol.Declared},
			Symbols:  []*semantic.Symbol{symbol},
			Type:     semantic.Resolve(symbol.Type),
		})
	}
	return declarations
}

func (a *Analyzer) new_scope() {
	a.scope = semantic.NewScope(a.scope)
}

func (a *Analyzer) destroy_scope() {
	a.scope = a.scope.Parent()
}
