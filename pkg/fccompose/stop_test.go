package fccompose

import (
	"context"
	"testing"
	"time"
)

// The guest is told to interrupt the runner a minute before the host's own limit, and nothing
// without a limit or with one that is too near.
func TestGuestStopsARunnerBeforeTheHostsLimit(t *testing.T) {
	now := time.Now()
	if got := stopAfterSec(context.Background(), now); got != 0 {
		t.Errorf("no limit: %d", got)
	}
	for limit, want := range map[time.Duration]int64{
		30 * time.Minute: 29 * 60,
		90 * time.Second: 30,
		time.Minute:      0,
		10 * time.Second: 0,
	} {
		ctx, cancel := context.WithDeadline(context.Background(), now.Add(limit))
		if got := stopAfterSec(ctx, now); got != want {
			t.Errorf("a limit of %s: the guest stops after %d seconds, not %d", limit, got, want)
		}
		cancel()
	}
}
