package requests

import (
	"context"
	"log/slog"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr"
)

// logProblem writes a line to the plugin's log. Every line goes through here:
// an error can name the address of a server, a folder or a key, and logs are
// passed on to others.
func logProblem(ctx context.Context, level slog.Level, message string, args ...any) {
	for i, arg := range args {
		if err, ok := arg.(error); ok {
			args[i] = clipText(arr.Redact(err))
		}
	}
	slog.Log(ctx, level, message, args...)
}
