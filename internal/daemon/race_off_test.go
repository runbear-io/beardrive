//go:build !race

package daemon

import "time"

const (
	backfillSetupWait    = 3 * time.Second
	backfillTestDeadline = 4 * time.Second
)
