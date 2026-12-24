package auth

import "fmt"

// ErrDisplayAsleep marks a macOS wake with networking but no graphics.
var ErrDisplayAsleep = fmt.Errorf("display asleep: %w", ErrRefreshDeferred)
