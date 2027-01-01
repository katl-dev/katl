package persistedrecord_test

import "github.com/katl-dev/katl/internal/generation"

// Writing a generation needs the writer version that release binaries set.
func init() { generation.SetWriterVersion("0.0.0-test") }
