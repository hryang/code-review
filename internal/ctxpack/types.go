// Package ctxpack deterministically compiles a shard-scoped context pack from a
// diff and a read-only snapshot filesystem so Review Lenses do not need to
// discover surrounding functions and callers through runtime tool loops.
package ctxpack

const (
	formHunkWindow  = "hunk_window"
	formFull        = "full"
	declKindFunc    = "func"
	declKindMethod  = "method"
	declKindType    = "type"
	declKindVar     = "var"
	declKindConst   = "const"
	pointerKindFile = "file"
)

// Pack is the rendered, budget-bounded context for one Review Shard.
type Pack struct {
	Body       string
	Complete   bool
	NeedsSplit bool
	Unexpanded []Pointer
	Usage      Usage
}

// Pointer identifies a context item that was folded rather than fully expanded.
type Pointer struct {
	Kind   string
	Path   string
	Symbol string
	Detail string
	Count  int
}

// Usage records context-pack layer sizes and fallback counts for telemetry.
type Usage struct {
	DiffBytes      int
	R0Bytes        int
	R1Bytes        int
	Folded         int
	Unexpanded     int
	ParseFallbacks int
	ReadFallbacks  int
}
