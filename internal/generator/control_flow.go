package generator

import (
	"fmt"
	tast "pascc/internal/ast_typed"
	"pascc/internal/utils"

	"github.com/dave/jennifer/jen"
)

func (g *Generator) genIf(i *tast.If) *jen.Statement {
	_if := jen.If(g.generate(i.Condition)).Block(g.genStatementBlock(i.Stmts)...)
	if i.Else != nil {
		_if.Else().Block(
			g.genStatementBlock(i.Else.Stmts)...,
		)
	}
	return _if
}

func (g *Generator) genWhile(w *tast.While) *jen.Statement {
	return jen.For(g.generate(w.Condition)).Block(g.genStatementBlock(w.Stmts)...)
}

func (g *Generator) genDoWhile(dw *tast.DoWhile) *jen.Statement {
	stmts := g.genStatementBlock(dw.Stmts)
	condition := g.generate(dw.Condition)
	if !dw.Until {
		condition = jen.Op("!").Add(condition)
	}
	_break := jen.If(condition).Block(jen.Break())
	stmts = append(stmts, _break)
	return jen.For().Block(stmts...)
}

func (g *Generator) genCase(c *tast.Case) *jen.Statement {
	values := utils.Map(c.Values, func(value tast.TypedExpr) jen.Code { return g.generate(value) })
	return jen.Case(values...).Block(g.genStatementBlock(c.Stmts)...)
}

// genSwitch emits a Go switch. PSeInt lets a value appear in more than one
// case and the first one wins; Go rejects a repeated constant, so a literal
// already handled by an earlier case is dropped, along with any case left
// without values.
func (g *Generator) genSwitch(s *tast.Switch) *jen.Statement {
	seen := map[string]bool{}
	var cases []jen.Code
	for _, c := range s.Cases {
		var values []jen.Code
		for _, value := range c.Values {
			code := g.generate(value)
			if isLiteral(value) {
				key := fmt.Sprintf("%#v", code)
				if seen[key] {
					continue
				}
				seen[key] = true
			}
			values = append(values, code)
		}
		if len(values) == 0 {
			continue
		}
		cases = append(cases, jen.Case(values...).Block(g.genStatementBlock(c.Stmts)...))
	}
	if len(s.Default) != 0 {
		cases = append(cases, jen.Default().Block(g.genStatementBlock(s.Default)...))
	}

	return jen.Switch(g.generate(s.Base)).Block(cases...)
}

func isLiteral(e tast.TypedExpr) bool {
	switch e.(type) {
	case *tast.NumberLiteral, *tast.StringLiteral, *tast.BooleanLiteral, tast.BooleanLiteral:
		return true
	}
	return false
}

func (g *Generator) genFor(f *tast.For) *jen.Statement {
	var _range *jen.Statement
	if f.Step == nil {
		_range = IterSteplessFunc().Call(g.generate(f.Start), g.generate(f.Until))
	} else {
		_range = IterFunc().Call(g.generate(f.Start), g.generate(f.Until), g.generate(f.Step))
	}

	body := []jen.Code{
		// Go rejects an unused range variable, while PSeInt permits a loop
		// variable to be omitted from the body.
		jen.Id("_").Op("=").Add(g.generate(f.Var)),
	}
	body = append(body, g.genStatementBlock(f.Stmts)...)

	_for := jen.For(
		g.generate(f.Var).Op(":=").Range().Add(_range),
	).Block(body...)

	return jen.Block(_for)
}

// genForEach ranges over pointers to the elements, so the loop variable (a
// reference symbol, emitted as *name) reads and writes the array itself.
func (g *Generator) genForEach(f *tast.ForEach) *jen.Statement {
	name := f.Var.Symbol.Name
	body := []jen.Code{jen.Id("_").Op("=").Id(name)}
	body = append(body, g.genStatementBlock(f.Stmts)...)
	return jen.For(
		jen.Id(name).Op(":=").Range().Id("TensorElements").Call(g.generate(f.Array)),
	).Block(body...)
}
