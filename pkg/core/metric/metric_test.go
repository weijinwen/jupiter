package metric

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVecBuildDuplicate(t *testing.T) {
	counterOpts := CounterVecOpts{
		Namespace: "jupiter_test",
		Name:      "dup_counter_total",
		Help:      "test counter",
		Labels:    []string{"code"},
	}
	c1 := counterOpts.Build()
	c2 := counterOpts.Build()
	assert.Same(t, c1.CounterVec, c2.CounterVec)
	assert.NotPanics(t, func() {
		c1.Inc("ok")
		c2.Add(2, "ok")
	})

	gaugeOpts := GaugeVecOpts{
		Namespace: "jupiter_test",
		Name:      "dup_gauge",
		Help:      "test gauge",
		Labels:    []string{"code"},
	}
	g1 := gaugeOpts.Build()
	g2 := gaugeOpts.Build()
	assert.Same(t, g1.GaugeVec, g2.GaugeVec)
	assert.NotPanics(t, func() {
		g1.Set(1, "ok")
		g2.Inc("ok")
		g2.Add(2, "ok")
	})

	histOpts := HistogramVecOpts{
		Namespace: "jupiter_test",
		Name:      "dup_hist_seconds",
		Help:      "test histogram",
		Labels:    []string{"code"},
	}
	h1 := histOpts.Build()
	h2 := histOpts.Build()
	assert.Same(t, h1.HistogramVec, h2.HistogramVec)
	assert.NotPanics(t, func() {
		h1.Observe(0.1, "ok")
		h2.Observe(0.2, "ok")
	})

	summaryOpts := SummaryVecOpts{
		Namespace: "jupiter_test",
		Name:      "dup_summary_seconds",
		Help:      "test summary",
		Labels:    []string{"code"},
	}
	s1 := summaryOpts.Build()
	s2 := summaryOpts.Build()
	assert.Same(t, s1.SummaryVec, s2.SummaryVec)
	assert.NotPanics(t, func() {
		s1.Observe(0.1, "ok")
		s2.Observe(0.2, "ok")
	})
}

func TestNewVecHelpers(t *testing.T) {
	require.NotPanics(t, func() {
		NewCounterVec("helper_counter_total", []string{"a"}).Inc("x")
		NewGaugeVec("helper_gauge", []string{"a"}).Set(1, "x")
		NewHistogramVec("helper_hist_seconds", []string{"a"}).Observe(0.1, "x")
	})
}
