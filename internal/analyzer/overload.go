package analyzer

import (
	"fmt"
	"strings"

	"pascc/internal/ast"
	tast "pascc/internal/ast_typed"
	"pascc/internal/i18n"
	"pascc/internal/semantic"
)

// PSeInt parameters are untyped: one function can be called with integers in
// one place and strings in another, as long as its body makes sense for each.
// Go has no such functions, so every user function is instantiated once per
// combination of argument types it is called with, and each instance is
// analyzed (and later generated) as its own, concretely typed function:
//
//	Funcion Sumar(a, b)  +  Sumar(1, 2), Sumar("a", "b")
//	  -> func Sumar_Entero_Entero(a, b int32), func Sumar_Cadena_Cadena(a, b string)
//
// An argument whose type is still unknown at the call (an implicit variable
// that is only assigned later, say) is not part of the instance's key: its
// parameter keeps an inference variable shared with the caller, so the body
// can type it, as before overloading existed.

// maxOverloads bounds the instances of one function, so a pathological
// program cannot make analysis explode.
const maxOverloads = 32

type genericFunction struct {
	decl      *ast.Function
	symbol    *semantic.Symbol
	instances []*functionInstance
	byKey     map[string]*functionInstance
}

type functionInstance struct {
	symbol *semantic.Symbol
	typed  *tast.Function
	// failed is set when the body did not analyze cleanly for these types.
	failed bool
}

func (a *Analyzer) declareFunctions(functions []*ast.Function) {
	for _, function := range functions {
		params := make([]semantic.Type, len(function.Arguments))
		for i := range params {
			params[i] = a.type_table.MakeInference()
		}
		symbol := &semantic.Symbol{
			Name: function.Name,
			Kind: semantic.SymbolFunction,
			Type: semantic.FunctionType{
				Params:      params,
				ByReference: append([]bool(nil), function.ByReference...),
				Return:      a.functionReturnType(function),
			},
		}
		if !a.scope.Declare(symbol) {
			a.errorf(function.NodeSpan(), i18n.FunctionAlreadyDeclared, function.Name)
			continue
		}
		generic := &genericFunction{decl: function, symbol: symbol, byKey: map[string]*functionInstance{}}
		a.generics[symbol] = generic
		a.genericOrder = append(a.genericOrder, generic)
	}
}

func (a *Analyzer) functionReturnType(function *ast.Function) semantic.Type {
	if function.HasReturn {
		return a.type_table.MakeInference()
	}
	return semantic.Void_T{}
}

// instantiate returns the instance of generic for the given argument types,
// analyzing its body the first time those types are seen. A nil entry (or a
// nil argTypes) stands for a type that is not known yet.
func (a *Analyzer) instantiate(generic *genericFunction, argTypes []semantic.Type) *functionInstance {
	decl := generic.decl
	keys := make([]string, len(decl.Arguments))
	params := make([]semantic.Type, len(decl.Arguments))
	for i := range params {
		var t semantic.Type
		if i < len(argTypes) {
			t = semantic.Resolve(argTypes[i])
		}
		if t == nil || !isConcrete(t) {
			keys[i] = "?"
			params[i] = a.type_table.MakeInference()
			continue
		}
		keys[i] = t.Signature().String()
		params[i] = t
	}
	key := strings.Join(keys, ",")
	if instance, ok := generic.byKey[key]; ok {
		return instance
	}
	if len(generic.instances) >= maxOverloads {
		a.errorf(decl.NodeSpan(), i18n.TooManyOverloads, decl.Name)
		return nil
	}

	instance := &functionInstance{symbol: &semantic.Symbol{
		Name: decl.Name,
		Kind: semantic.SymbolFunction,
		Type: semantic.FunctionType{
			Params:      params,
			ByReference: append([]bool(nil), decl.ByReference...),
			Return:      a.functionReturnType(decl),
		},
	}}
	// Registered before the body is analyzed, so recursive calls reuse it.
	generic.byKey[key] = instance
	generic.instances = append(generic.instances, instance)

	checkpoint := a.Checkpoint()
	instance.typed = a.analyze_function(decl, instance.symbol)
	instance.failed = a.AnyErrorSince(checkpoint)
	return instance
}

// isConcrete reports whether t has no unresolved inference left in it.
func isConcrete(t semantic.Type) bool {
	switch t := semantic.Resolve(t).(type) {
	case *semantic.InferType:
		return false
	case semantic.ArrayType:
		return isConcrete(t.Elem)
	case semantic.Void_T, semantic.Invalid_T, semantic.UntypedNumber_T:
		return false
	}
	return true
}

// analyze_user_call types a call to a function declared in the program,
// selecting (or creating) the instance for the arguments' types.
func (a *Analyzer) analyze_user_call(call *ast.Postfix, callable *tast.VariableExpr, generic *genericFunction) tast.TypedExpr {
	decl := generic.decl
	if len(call.Arguments) != len(decl.Arguments) {
		a.errorf(call.NodeSpan(), i18n.ArgCountMismatch, len(decl.Arguments), len(call.Arguments))
		return tast.ErrorExpr{NodeInfo: call.NodeInfo}
	}

	args := make([]tast.TypedExpr, len(call.Arguments))
	types := make([]semantic.Type, len(call.Arguments))
	for i, arg := range call.Arguments {
		typed := a.analyze_expression(arg)
		if !a.assert_nonvoid(typed) || semantic.IsInvalid(typed.Type()) {
			return tast.ErrorExpr{NodeInfo: call.NodeInfo}
		}
		byReference := i < len(decl.ByReference) && decl.ByReference[i]
		if !byReference {
			typed = defaultUntypedNumber(typed)
		}
		args[i] = typed
		types[i] = typed.Type()
	}

	instance := a.instantiate(generic, types)
	if instance == nil {
		return tast.ErrorExpr{NodeInfo: call.NodeInfo}
	}
	if instance.failed {
		names := make([]string, len(types))
		for i, t := range types {
			names[i] = semantic.DisplayType(t)
		}
		a.errorf(call.NodeSpan(), i18n.InvalidOverloadCall, decl.Name, strings.Join(names, ", "))
		return tast.ErrorExpr{NodeInfo: call.NodeInfo}
	}

	target := &tast.VariableExpr{NodeInfo: callable.NodeInfo, Symbol: instance.symbol}
	fnType := semantic.Resolve(instance.symbol.Type).(semantic.FunctionType)
	return a.bind_call(call, target, fnType, args)
}

// finalizeFunctions settles the types inference could not, names every
// instance, and returns the functions to generate, in declaration order.
func (a *Analyzer) finalizeFunctions() []*tast.Function {
	var functions []*tast.Function
	for _, generic := range a.genericOrder {
		decl := generic.decl
		for _, instance := range generic.instances {
			typed := instance.typed
			typed.Stmts = append(a.implicitDeclarations(typed.ImplicitSymbols, false), typed.Stmts...)
			for _, symbol := range typed.ImplicitSymbols {
				defaultInference(symbol.Type)
			}
			fnType := semantic.Resolve(instance.symbol.Type).(semantic.FunctionType)
			for i, param := range fnType.Params {
				if defaultInference(param) {
					a.warnf(decl.NodeSpan(), i18n.CannotInferParameter, decl.Arguments[i])
				}
			}
			if decl.HasReturn {
				if defaultInference(fnType.Return) {
					a.warnf(decl.NodeSpan(), i18n.CannotInferReturn, decl.Name)
				}
			}
		}

		// A function used with a single set of types keeps its own name.
		// Instances that ended up with the same types (one was keyed on a
		// type that was still unknown) are the same function: emit it once.
		suffixes := make([]string, len(generic.instances))
		distinct := map[string]bool{}
		for i, instance := range generic.instances {
			suffixes[i] = overloadSuffix(semantic.Resolve(instance.symbol.Type).(semantic.FunctionType))
			distinct[suffixes[i]] = true
		}
		emitted := map[string]bool{}
		for i, instance := range generic.instances {
			name := decl.Name
			if len(distinct) > 1 {
				name += "_" + suffixes[i]
			}
			instance.symbol.Name = name
			instance.typed.Name = name
			if !emitted[name] {
				emitted[name] = true
				functions = append(functions, instance.typed)
			}
		}
	}
	return functions
}

// defaultInference settles every inference left unresolved in t, including
// the element type of an array, as Cadena. It reports whether it settled any.
func defaultInference(t semantic.Type) bool {
	switch t := semantic.Resolve(t).(type) {
	case *semantic.InferType:
		t.Resolved = semantic.String_T{}
		return true
	case semantic.ArrayType:
		return defaultInference(t.Elem)
	}
	return false
}

func overloadSuffix(fnType semantic.FunctionType) string {
	parts := make([]string, len(fnType.Params))
	for i, param := range fnType.Params {
		parts[i] = overloadTypeName(param)
	}
	return strings.Join(parts, "_")
}

func overloadTypeName(t semantic.Type) string {
	switch t := semantic.Resolve(t).(type) {
	case semantic.Integer_T:
		return "Entero"
	case semantic.Real_T:
		return "Real"
	case semantic.String_T:
		return "Cadena"
	case semantic.Bool_T:
		return "Logico"
	case semantic.ArrayType:
		if t.Rank <= 1 {
			return "Arreglo" + overloadTypeName(t.Elem)
		}
		return fmt.Sprintf("Arreglo%dD%s", t.Rank, overloadTypeName(t.Elem))
	}
	return "Cadena"
}
