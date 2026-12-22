package cli

import (
	"context"
	"fmt"
	"io"

	"github.com/hryang/code-review/internal/protocol"
)

func runStatus(_ context.Context, _ []string, _ io.Reader, _, stderr io.Writer, _ *Dependencies) int {
	_, _ = fmt.Fprintf(stderr, "status: not implemented yet\n")
	return protocol.ExitRuntimeError
}
