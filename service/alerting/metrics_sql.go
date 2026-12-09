package alerting

import (
	"context"
	"strings"

	"github.com/QuantumNous/new-api/model"
)

func measureMinuteMetric(ctx context.Context, s model.AlertRuleSpec, t MonitoredTarget, m Measurement) (Measurement, error) {
	v, ok, err := readMinutes(ctx, s, t, m.WindowStart, m.WindowEnd)
	if err != nil || !ok {
		m.Status, m.Reason = "partial", "window_coverage"
		return m, err
	}
	m.Samples = v.Success + v.Failures
	m.AttributionCovered = v.Unattributed == 0
	switch s.Condition.Metric {
	case "request_count":
		m.Value, m.Samples = v.Requests, v.Requests
	case "success_rate":
		m.Numerator = v.Success
	case "failure_rate":
		m.Numerator = v.Failures
	case "timeout_rate":
		m.Numerator = v.Timeouts
	case "timeout_count":
		m.Value = v.Timeouts
	case "slow_request_count", "slow_request_rate":
		m.Value, m.Numerator, m.Samples, m.Missing = v.Slow, v.Slow, v.Duration.Count, v.Requests-v.Duration.Count
	case "duration_ms", "ttft_ms":
		d := v.Duration
		if s.Condition.Metric == "ttft_ms" {
			d = v.FirstOutput
		}
		m.ValueMin, m.ValueMax = d.bounds(s.Condition.Aggregation)
		m.Value = m.ValueMin + (m.ValueMax-m.ValueMin)/2
		m.Samples, m.Missing = d.Count, v.Requests-d.Count
		for _, threshold := range []int64{s.Condition.ThresholdMS, s.Condition.RecoveryThresholdMS} {
			if matches(m.ValueMin, threshold, s.Condition.Operator) != matches(m.ValueMax, threshold, s.Condition.Operator) {
				m.Status, m.Reason = "partial", "percentile_threshold_uncertain"
			}
		}
	case "consecutive_failures":
		if v.Run != nil {
			m.Value = v.Run.Count
			if v.Run.Uncertain != 0 {
				m.Status, m.Reason = "partial", "failure_sequence_coverage"
			}
		}
	case "spend_net":
		m.Samples, m.Value = v.UsageRequests, v.Quota
	case "input_tokens":
		m.Samples, m.Value = v.UsageRequests, v.Input
	case "output_tokens":
		m.Samples, m.Value = v.UsageRequests, v.Output
	case "cached_tokens":
		m.Samples, m.Value = v.UsageRequests, v.Cached
	case "cache_write_5m_tokens":
		m.Samples, m.Value = v.UsageRequests, v.Write5m
	case "cache_write_1h_tokens":
		m.Samples, m.Value = v.UsageRequests, v.Write1h
	default:
		return m, ErrInvalid
	}
	if strings.HasSuffix(s.Condition.Metric, "_rate") && m.Samples > 0 {
		m.Value = m.Numerator * 10000 / m.Samples
	}
	if m.Samples < int64(s.Condition.MinSamples) && s.Condition.Metric != "request_count" {
		m.Status, m.Reason = "warming_up", "insufficient_samples"
	}
	return m, nil
}
