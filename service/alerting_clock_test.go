package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAlertClockResumesAfterACompleteMinute(t *testing.T) {
	start := time.Date(2026, 11, 25, 17, 45, 10, 0, time.UTC)
	for _, jump := range []time.Duration{2 * time.Hour, -10 * time.Minute} {
		t.Run(jump.String(), func(t *testing.T) {
			var clock alertClock
			require.False(t, clock.observe(start, 0))
			before := start.Add(time.Minute)
			require.False(t, clock.observe(before, time.Minute))
			after := before.Add(jump + time.Second)
			uptime := time.Minute + time.Second
			require.True(t, clock.observe(after, uptime))
			ready := before.Truncate(time.Minute).Add(2*time.Minute + 35*time.Second)
			if jump > 0 {
				ready = after.Truncate(time.Minute).Add(2*time.Minute + 35*time.Second)
			}
			assert.True(t, alertClockWarming(after, clock.validSince))
			assert.True(t, alertClockWarming(ready.Add(-time.Millisecond), clock.validSince))
			require.False(t, clock.observe(ready, uptime+ready.Sub(after)))
			assert.False(t, alertClockWarming(ready, clock.validSince))
		})
	}
}
