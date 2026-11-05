// Package cel evaluates Open Foundry CEL expressions in-process.
package cel

import (
	"fmt"
	"sync"
	"time"

	"cel.dev/cel-go/cel"
	celenv "cel.dev/cel-go/common/env"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"

	"github.com/openfoundry/runtime/spi"
)

var (
	evalOnce sync.Once
	evalInst *evaluator
	evalErr  error
)

type evaluator struct {
	base *cel.Env
}

func instance() (*evaluator, error) {
	evalOnce.Do(func() {
		evalInst, evalErr = newEvaluator()
	})
	return evalInst, evalErr
}

func newEvaluator() (*evaluator, error) {
	env, err := cel.NewCustomEnv(
		cel.StdLib(cel.StdLibSubset(&celenv.LibrarySubset{
			ExcludeFunctions: []*celenv.Function{
				celenv.NewFunction("duration"),
			},
		})),
		cel.Lib(&openFoundryLib{}),
	)
	if err != nil {
		return nil, fmt.Errorf("creating CEL environment: %w", err)
	}
	return &evaluator{base: env}, nil
}

// Eval compiles and runs expr against vars. Variables are dynamic.
// Object maps drop SPI system fields, alias _id as id, and keep nil
// business fields. time.Time values are timestamps. Compile and runtime
// failures wrap spi.ErrCelEval.
func Eval(expr string, vars map[string]any) (any, error) {
	ev, err := instance()
	if err != nil {
		return nil, wrapEval(err)
	}
	norm := normalizeVars(vars)
	env, err := ev.envFor(norm)
	if err != nil {
		return nil, wrapEval(err)
	}
	ast, iss := env.Compile(expr)
	if iss != nil && iss.Err() != nil {
		return nil, wrapEval(iss.Err())
	}
	prg, err := env.Program(ast)
	if err != nil {
		return nil, wrapEval(err)
	}
	out, _, err := prg.Eval(norm)
	if err != nil {
		return nil, wrapEval(err)
	}
	if out == nil || out.Type() == types.NullType {
		return nil, nil
	}
	if types.IsError(out) {
		return nil, wrapEval(fmt.Errorf("%v", out))
	}
	return nativeResult(out), nil
}

func wrapEval(err error) error {
	return fmt.Errorf("%w: %w", spi.ErrCelEval, err)
}

func (e *evaluator) envFor(vars map[string]any) (*cel.Env, error) {
	if len(vars) == 0 {
		return e.base, nil
	}
	opts := make([]cel.EnvOption, 0, len(vars))
	for name := range vars {
		opts = append(opts, cel.Variable(name, cel.DynType))
	}
	return e.base.Extend(opts...)
}

func normalizeVars(vars map[string]any) map[string]any {
	if len(vars) == 0 {
		return map[string]any{}
	}
	out := make(map[string]any, len(vars))
	for k, v := range vars {
		out[k] = normalize(v)
	}
	return out
}

func normalize(v any) any {
	switch t := v.(type) {
	case nil:
		return nil
	case time.Time:
		return t
	case spi.OntologyObject:
		return normalizeMap(t)
	case map[string]any:
		return normalizeMap(t)
	case []any:
		out := make([]any, len(t))
		for i, elem := range t {
			out[i] = normalize(elem)
		}
		return out
	default:
		return v
	}
}

func normalizeMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	var id any
	var sawID bool
	for k, v := range m {
		if k == spi.FieldID {
			id = normalize(v)
			sawID = true
		}
		if spi.IsSystemField(k) {
			continue
		}
		out[k] = normalize(v)
	}
	if _, exists := out["id"]; !exists && sawID {
		out["id"] = id
	}
	return out
}

func nativeResult(v ref.Val) any {
	switch val := v.Value().(type) {
	case time.Time:
		return val
	case time.Duration:
		return val
	default:
		return val
	}
}
