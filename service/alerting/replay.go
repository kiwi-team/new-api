package alerting

import (
	"context"
	"slices"
	"time"

	"github.com/QuantumNous/new-api/model"
)

type ReplayPoint struct {
	Target      MonitoredTarget `json:"target"`
	At          int64           `json:"at"`
	Measurement Measurement     `json:"measurement"`
	Matched     bool            `json:"matched"`
}

// ThresholdMatch uses the same threshold units and comparator as evaluation.
func (m Measurement) ThresholdMatch(spec model.AlertRuleSpec) *bool {
	if m.Status != "complete" || spec.Trigger.Mode == "schedule_report" {
		return nil
	}
	threshold, err := RuleThreshold(spec, false)
	if err != nil {
		return nil
	}
	matched := matches(m.Value, threshold, spec.Condition.Operator)
	return &matched
}

// ReplayRule reads recorded facts only. It never creates rule states, jobs or
// holds. Missing historical coverage stays explicit; replay cannot prove facts
// from before collection or reconstruct an unrecorded budget balance.
func ReplayRule(ctx context.Context, rule model.AlertRule, spec model.AlertRuleSpec, start, end int64, steps int, now time.Time) ([]ReplayPoint, error) {
	if !slices.Contains(Metrics, spec.Condition.Metric) || steps < 1 || steps > 24 || start >= end || end > now.UnixMilli() || start < now.Add(-7*24*time.Hour).UnixMilli() || spec.Condition.Window.Type == "cumulative" || spec.Condition.Metric == "balance_remaining" || spec.Condition.Metric == "budget_remaining_ratio" || systemMetric(spec.Condition.Metric) {
		return nil, ErrInvalid
	}
	targets, err := ResolveTargets(ctx, rule, spec)
	if err != nil {
		return nil, err
	}
	if len(targets) > 10 {
		return nil, ErrInvalid
	}
	threshold, err := RuleThreshold(spec, false)
	if err != nil {
		return nil, err
	}
	watermark, sourceStatus, sourceReason, err := SourceWatermark(ctx, now)
	if err != nil {
		return nil, err
	}
	if sourceStatus == "complete" && metricNamespace(spec) == "usage" {
		sourceStatus, sourceReason, err = UsageCoverage(ctx, now)
		if err != nil {
			return nil, err
		}
	}
	if sourceStatus == "complete" {
		end = min(end, watermark)
		if end <= start {
			return nil, ErrInvalid
		}
	}
	points := make([]ReplayPoint, 0, len(targets)*steps)
	for _, target := range targets {
		var lastAt int64
		for i := range steps {
			at := time.UnixMilli(start + (end-start)*int64(i+1)/int64(steps)).Truncate(time.Minute).UnixMilli()
			if at == lastAt || at < start {
				continue
			}
			lastAt = at
			historical := rule
			historical.ID = 0
			historical.EffectiveAt = start - 24*time.Hour.Milliseconds()
			windowStart, windowEnd, _, err := WindowBounds(historical, spec.Condition, time.UnixMilli(at))
			if err != nil {
				return nil, err
			}
			m := Measurement{Status: "complete", WindowStart: windowStart, WindowEnd: windowEnd, AttributionCovered: true}
			if trafficMetric(spec.Condition.Metric) {
				m, err = measureTraffic(ctx, historical, spec, target, m, now)
			} else {
				m, err = measureMinuteMetric(ctx, spec, target, m)
			}
			if err != nil {
				return nil, err
			}
			status, reason, err := WindowCoverage(ctx, windowStart, windowEnd, now)
			if err != nil {
				return nil, err
			}
			if status == "complete" && metricNamespace(spec) == "usage" {
				status, reason, err = usageCoverageRange(ctx, windowStart, windowEnd)
				if err != nil {
					return nil, err
				}
			}
			if status != "complete" {
				m.Status, m.Reason = status, reason
			}
			if sourceStatus != "complete" {
				m.Status, m.Reason = sourceStatus, sourceReason
			}
			points = append(points, ReplayPoint{Target: target, At: at, Measurement: m, Matched: m.Status == "complete" && matches(m.Value, threshold, spec.Condition.Operator)})
		}
	}
	return points, nil
}
