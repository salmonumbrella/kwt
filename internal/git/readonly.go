package git

import (
	"context"
	"os"
)

// NewReadOnly preserves repository routing while preventing network access and optional writes.
func NewReadOnly(ctx context.Context, dir string) *Git {
	return &Git{workDir: dir, ctx: ctx, environment: environmentWithOverrides(os.Environ(), map[string]string{
		"GIT_NO_LAZY_FETCH": "1", "GIT_ALLOW_PROTOCOL": "", "GIT_OPTIONAL_LOCKS": "0", "GIT_TERMINAL_PROMPT": "0",
	})}
}
