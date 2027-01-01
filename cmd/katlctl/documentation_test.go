package main

import (
	"context"
	"io"
	"path/filepath"
	"testing"

	"github.com/katl-dev/katl/internal/clidocs"
)

func TestDocumentedKatlctlCommandsAndFlagsExist(t *testing.T) {
	clidocs.Check(t, filepath.Join("..", ".."), newKatlctlCommand(context.Background(), io.Discard, io.Discard))
}
