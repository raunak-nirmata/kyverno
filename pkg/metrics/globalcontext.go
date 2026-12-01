package metrics

import (
	"context"

	"github.com/go-logr/logr"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

func GetGlobalContextMetrics() GlobalContextMetrics {
	if metricsConfig == nil {
		return nil
	}
	return metricsConfig.GlobalContextMetrics()
}

// GlobalContextMetrics is a gauge of current GlobalContextEntry spec state (how many projections,
// right now, use each language), not a counter of events: the globalcontext controller is not
// leader-elected and reconciles on every replica, so a counter incremented per reconcile would
// multiply by replica count. A gauge recomputed from the current GlobalContextEntry list is
// idempotent per replica, so scraping all replicas and taking the max (not the sum) gives the
// cluster-wide answer. Cardinality is bounded: the language label has the single value cel.
type GlobalContextMetrics interface {
	// ObserveProjectionLanguage reports the number of projections, across every current
	// GlobalContextEntry, written in the given language (cel).
	ObserveProjectionLanguage(ctx context.Context, observer metric.Observer, language string, count int)
	RegisterCallback(f metric.Callback) (metric.Registration, error)
}

type globalContextMetrics struct {
	languageMetric metric.Int64ObservableGauge
	meter          metric.Meter
	callback       metric.Callback

	logger logr.Logger
}

func (m *globalContextMetrics) init(meter metric.Meter) {
	var err error

	m.languageMetric, err = meter.Int64ObservableGauge(
		"kyverno_globalcontextentry_projection_language",
		metric.WithDescription("the current number of GlobalContextEntry projections by language (cel); reported identically by every replica, take the max across instances rather than summing"),
	)
	if err != nil {
		m.logger.Error(err, "Failed to create instrument, kyverno_globalcontextentry_projection_language")
	}

	m.meter = meter

	if m.callback != nil {
		if _, err := m.meter.RegisterCallback(m.callback, m.languageMetric); err != nil {
			m.logger.Error(err, "failed to register callback for global context metrics")
		}
	}
}

func (m *globalContextMetrics) ObserveProjectionLanguage(ctx context.Context, observer metric.Observer, language string, count int) {
	if m.languageMetric == nil {
		return
	}
	observer.ObserveInt64(m.languageMetric, int64(count), metric.WithAttributes(attribute.String("language", language)))
}

func (m *globalContextMetrics) RegisterCallback(f metric.Callback) (metric.Registration, error) {
	if m.meter == nil {
		return nil, nil
	}

	m.callback = f
	return m.meter.RegisterCallback(f, m.languageMetric)
}
