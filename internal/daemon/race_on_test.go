//go:build race

package daemon

import "time"

const (
	backfillSetupWait    = 10 * time.Second
	backfillTestDeadline = 8 * time.Second
)
