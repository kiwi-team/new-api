package alerting

import (
	"strconv"
	"testing"

	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConsecutiveFailuresAcrossCollectors(t *testing.T) {
	collect := func(events ...model.AlertObservation) minuteCounts {
		var v minuteCounts
		for _, e := range events {
			e.Kind = "finished"
			v.add(e, 0, minuteMetrics{sequence: true})
		}
		return v
	}
	first := collect(model.AlertObservation{OccurredAt: 10, Outcome: "failure"}, model.AlertObservation{OccurredAt: 20, Outcome: "failure"})
	second := collect(model.AlertObservation{OccurredAt: 5, Outcome: "success"}, model.AlertObservation{OccurredAt: 25, Outcome: "timeout"})
	for _, pair := range [][2]minuteCounts{{first, second}, {second, first}} {
		total := pair[0]
		total.merge(pair[1])
		require.NotNil(t, total.Run)
		assert.EqualValues(t, 3, total.Run.Count)
		assert.Zero(t, total.Run.Uncertain)
	}
	// The compact first run straddles another node's success. The order
	// within the run is unknown until a subsequent success resets it.
	total := first
	total.merge(collect(model.AlertObservation{OccurredAt: 15, Outcome: "success"}))
	require.NotZero(t, total.Run.Uncertain)
	total.merge(collect(model.AlertObservation{OccurredAt: 30, Outcome: "success"}, model.AlertObservation{OccurredAt: 35, Outcome: "failure"}))
	assert.EqualValues(t, 1, total.Run.Count)
	assert.Zero(t, total.Run.Uncertain)
}

func TestDiagnosticSamplingSpreadsConsecutiveRequestIDs(t *testing.T) {
	// Live gateway IDs share the boot prefix and use a hexadecimal sequence.
	// A clustered sampler previously exhausted the minute cap within one burst.
	var chunks [4]int
	for seq := range 1024 {
		if stableSample("benchmark-boot-"+strconv.FormatInt(int64(seq), 16)) < 100 {
			chunks[seq/256]++
		}
	}
	total := 0
	for _, n := range chunks {
		assert.Positive(t, n)
		total += n
	}
	assert.InDelta(t, 10, total, 7)
}
