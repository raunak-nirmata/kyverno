package externalapi

import (
	"context"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/kyverno/kyverno/pkg/cel/compiler"
)

// queryProgram adapts a Search-style test double to a cel.Program, so tests can control
// projection results, errors, and blocking without compiling CEL.
type queryProgram struct {
	cel.Program // unused methods panic if called

	query interface {
		Search(data any) (any, error)
	}
}

func (p queryProgram) Eval(vars any) (ref.Val, *cel.EvalDetails, error) {
	return p.ContextEval(context.Background(), vars)
}

func (p queryProgram) ContextEval(_ context.Context, vars any) (ref.Val, *cel.EvalDetails, error) {
	input := vars.(map[string]any)[compiler.ObjectKey]
	result, err := p.query.Search(input)
	if err != nil {
		return nil, nil, err
	}
	return types.DefaultTypeAdapter.NativeToValue(result), nil, nil
}
