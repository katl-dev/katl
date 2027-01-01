//go:build !linux

package generation

import "errors"

// Activation runs only on KatlOS; this keeps katlctl buildable elsewhere.
var exchangeDirs = func(string, string) error {
	return errors.New("activation requires Linux")
}
