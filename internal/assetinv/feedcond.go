package assetinv

import (
	"fmt"
	"sync"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/types"
	"cloud.google.com/go/asset/apiv1/assetpb"
)

// A feed's condition is a CEL expression over temporal_asset, a
// google.cloud.asset.v1.TemporalAsset, by its proto field names
// (temporal_asset.prior_asset_state, temporal_asset.asset.iam_policy),
// as https://docs.cloud.google.com/asset-inventory/docs/monitoring-asset-changes-with-condition
// shows; an update is published only when it is true.

var (
	feedEnvOnce sync.Once
	feedEnv     *cel.Env
	feedEnvErr  error
)

func env() (*cel.Env, error) {
	feedEnvOnce.Do(func() {
		feedEnv, feedEnvErr = cel.NewEnv(
			cel.Types(&assetpb.TemporalAsset{}),
			cel.Container("google.cloud.asset.v1"),
			cel.Variable("temporal_asset", cel.ObjectType("google.cloud.asset.v1.TemporalAsset")))
	})
	return feedEnv, feedEnvErr
}

// MaxConditionLength is the documented limit of a feed condition's
// expression, in characters.
const MaxConditionLength = 3000

// Condition is a compiled feed condition.
type Condition struct {
	prg cel.Program
}

// CompileCondition compiles a feed's condition expression; it must be a
// boolean.
func CompileCondition(expression string) (*Condition, error) {
	e, err := env()
	if err != nil {
		return nil, err
	}
	ast, iss := e.Compile(expression)
	if iss != nil && iss.Err() != nil {
		return nil, fmt.Errorf("Invalid condition expression: %v", iss.Err())
	}
	if ast.OutputType() != cel.BoolType {
		return nil, fmt.Errorf("Invalid condition expression: it must evaluate to a boolean, not %s.", ast.OutputType())
	}
	prg, err := e.Program(ast)
	if err != nil {
		return nil, fmt.Errorf("Invalid condition expression: %v", err)
	}
	return &Condition{prg: prg}, nil
}

// Eval is the condition on an update; an error is false.
func (c *Condition) Eval(ta *assetpb.TemporalAsset) bool {
	if c == nil {
		return true
	}
	v, _, err := c.prg.Eval(map[string]any{"temporal_asset": ta})
	if err != nil {
		return false
	}
	return v == types.True
}
