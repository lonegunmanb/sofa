package run

import "errors"

// ErrSystemPaused is the sentinel returned when an operation is blocked by the durable global
// system pause lock. REST maps it to 409 with error_code SYSTEM_PAUSED.
var ErrSystemPaused = errors.New("system is globally paused")
