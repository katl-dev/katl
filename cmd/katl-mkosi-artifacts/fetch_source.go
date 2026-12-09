package main

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/katl-dev/katl/internal/sourcefetch"
)

func runFetchSource(args []string) error {
	if len(args) != 3 {
		return fmt.Errorf("fetch-source requires URL DESTINATION SHA256")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	return sourcefetch.Fetch(ctx, &http.Client{Timeout: 3 * time.Minute}, args[0], args[1], args[2], 256<<20)
}
