//go:build !linux

package schedbatch

import (
	"errors"
	"fmt"
)

// Apply is Linux only; elsewhere it changes nothing.
func Apply() (Result, error) {
	return Result{}, fmt.Errorf("schedbatch: %w", errors.ErrUnsupported)
}
