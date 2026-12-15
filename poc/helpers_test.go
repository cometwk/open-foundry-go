package poc

// Shared test helpers of the stage suites. The stage files live in one
// package and were written independently; what follows is the logic several
// stages need verbatim. The per-stage wrappers keep their own names and
// failure wording.

import (
	"strconv"
	"testing"

	cyphersql "github.com/vmikhailov/cypher-sql-go"
)

// mustCompileAction is the single fatal wrapper around cypher-sql-go's
// CompileWithOptions. Every stage-level MustCompile helper delegates to it
// and keeps its own wording through action ("compile", "compile with
// params", "compile with schema", ...), which lands in the message as
// "<action> %q: %v".
func mustCompileAction(tb testing.TB, action, cypher string, params map[string]any, cfg cyphersql.SchemaConfig) *cyphersql.CompiledQuery {
	tb.Helper()
	q, err := cyphersql.CompileWithOptions(cypher, params, cfg)
	if err != nil {
		tb.Fatalf("%s %q: %v", action, cypher, err)
	}
	return q
}

// fmtFloat renders v with prec digits after the decimal point — the value
// format the stage metrics share.
func fmtFloat(v float64, prec int) string {
	return strconv.FormatFloat(v, 'f', prec, 64)
}
