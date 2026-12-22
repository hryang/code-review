package cli

import (
	"context"
	"fmt"
	"io"

	"github.com/hryang/code-review/internal/protocol"
)

func runSkill(_ context.Context, _ []string, _ io.Reader, _, stderr io.Writer, _ *Dependencies) int {
	_, _ = fmt.Fprintf(stderr, "skill: not implemented yet\n")
	return protocol.ExitRuntimeError
}
