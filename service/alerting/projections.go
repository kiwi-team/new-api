package alerting

import "github.com/QuantumNous/new-api/model"

type freshMetricKey struct{}

func metricNamespace(spec model.AlertRuleSpec) string {
	switch spec.Condition.Metric {
	case "spend_net", "input_tokens", "output_tokens", "cached_tokens", "cache_write_5m_tokens", "cache_write_1h_tokens":
		return "usage"
	}
	return "health"
}
