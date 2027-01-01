package bootstrapruntime

import (
	"os"
	"testing"

	"github.com/katl-dev/katl/internal/generation"
)

// TestMain states the writer version that every shipped binary states at start,
// without which no generation with extension records can be written.
func TestMain(m *testing.M) {
	generation.SetWriterVersion("2026.12.0")
	os.Exit(m.Run())
}
