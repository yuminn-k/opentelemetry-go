// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package x

import (
	"encoding/binary"
	"math"
	mrand "math/rand"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// intentSampler is a ComposableSampler returning a fixed intent.
type intentSampler SamplingIntent

func (s intentSampler) GetSamplingIntent(ComposableSamplingParameters) SamplingIntent {
	return SamplingIntent(s)
}

func (intentSampler) Description() string { return "intent" }

// traceIDWithRandomness returns a trace ID whose least significant 56 bits
// are r.
func traceIDWithRandomness(r uint64) trace.TraceID {
	var tid trace.TraceID
	tid[0] = 0x01
	binary.BigEndian.PutUint64(tid[8:], r)
	return tid
}

func samplingParams(t *testing.T, traceID trace.TraceID, tracestate string) sdktrace.SamplingParameters {
	t.Helper()
	p := sdktrace.SamplingParameters{ParentContext: t.Context(), TraceID: traceID}
	if tracestate == "" {
		return p
	}
	ts, err := trace.ParseTraceState(tracestate)
	require.NoError(t, err)
	p.ParentContext = trace.ContextWithSpanContext(t.Context(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    traceID,
		SpanID:     trace.SpanID{0x01},
		TraceFlags: trace.FlagsSampled,
		TraceState: ts,
	}))
	return p
}

func TestComposableDescription(t *testing.T) {
	for _, tc := range []struct {
		sampler ComposableSampler
		want    string
	}{
		{ComposableAlwaysOn(), "ComposableAlwaysOn"},
		{ComposableAlwaysOff(), "ComposableAlwaysOff"},
		{ComposableProbability(0.25), "ComposableProbability{0.25}"},
		{ComposableProbability(1), "ComposableProbability{1}"},
		{ComposableProbability(2), "ComposableProbability{1}"},
		{ComposableProbability(0), "ComposableAlwaysOff"},
		{ComposableProbability(-1), "ComposableAlwaysOff"},
		{ComposableProbability(math.NaN()), "ComposableAlwaysOff"},
		{ComposableProbability(0x1p-57), "ComposableAlwaysOff"},
	} {
		assert.Equal(t, tc.want, tc.sampler.Description())
	}
	assert.Equal(
		t,
		"CompositeSampler{ComposableProbability{0.5}}",
		CompositeSampler(ComposableProbability(0.5)).Description(),
	)
	assert.Equal(t, "CompositeSampler{ComposableAlwaysOff}", CompositeSampler(nil).Description())
}

func TestComposableSamplingIntent(t *testing.T) {
	for _, tc := range []struct {
		name    string
		sampler ComposableSampler
		want    SamplingIntent
	}{
		{"AlwaysOn", ComposableAlwaysOn(), SamplingIntent{HasThreshold: true, Threshold: 0, AdjustedCountReliable: true}},
		{"AlwaysOff", ComposableAlwaysOff(), SamplingIntent{}},
		{"Probability 1", ComposableProbability(1), SamplingIntent{HasThreshold: true, Threshold: 0, AdjustedCountReliable: true}},
		{"Probability 0.25", ComposableProbability(0.25), SamplingIntent{HasThreshold: true, Threshold: 0xc0000000000000, AdjustedCountReliable: true}},
		{"Probability 0.01", ComposableProbability(0.01), SamplingIntent{HasThreshold: true, Threshold: 0xfd70a000000000, AdjustedCountReliable: true}},
		{"Probability 2^-56", ComposableProbability(0x1p-56), SamplingIntent{HasThreshold: true, Threshold: maxAdjustedCount - 1, AdjustedCountReliable: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.sampler.GetSamplingIntent(ComposableSamplingParameters{}))
		})
	}
}

func TestCompositeSamplerDecision(t *testing.T) {
	const half = 0x80000000000000
	for _, tc := range []struct {
		name       string
		sampler    ComposableSampler
		randomness uint64
		tracestate string
		want       sdktrace.SamplingDecision
	}{
		{"AlwaysOn", ComposableAlwaysOn(), 0, "", sdktrace.RecordAndSample},
		{"AlwaysOff", ComposableAlwaysOff(), randomnessMask, "", sdktrace.Drop},
		{"randomness equal to threshold is sampled", ComposableProbability(0.5), half, "", sdktrace.RecordAndSample},
		{"randomness below threshold is dropped", ComposableProbability(0.5), half - 1, "", sdktrace.Drop},
		{"explicit rv is used over trace ID", ComposableProbability(0.5), half - 1, "ot=rv:80000000000000", sdktrace.RecordAndSample},
		{"explicit rv can drop", ComposableProbability(0.5), half, "ot=rv:7fffffffffffff", sdktrace.Drop},
		{"invalid rv falls back to trace ID", ComposableProbability(0.5), half, "ot=rv:7FFFFFFFFFFFFF", sdktrace.RecordAndSample},
		{"short rv falls back to trace ID", ComposableProbability(0.5), half - 1, "ot=rv:8", sdktrace.Drop},
		{"parent threshold does not affect decision", ComposableProbability(0.5), half, "ot=th:f", sdktrace.RecordAndSample},
		{"threshold out of range is dropped", intentSampler{HasThreshold: true, Threshold: maxAdjustedCount, AdjustedCountReliable: true}, randomnessMask, "", sdktrace.Drop},
		{"no threshold is dropped", intentSampler{Threshold: 0, AdjustedCountReliable: true}, randomnessMask, "", sdktrace.Drop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := CompositeSampler(
				tc.sampler,
			).ShouldSample(samplingParams(t, traceIDWithRandomness(tc.randomness), tc.tracestate))
			assert.Equal(t, tc.want, got.Decision)
		})
	}
}

func TestCompositeSamplerTraceState(t *testing.T) {
	const sample, drop = randomnessMask, 0
	for _, tc := range []struct {
		name       string
		sampler    ComposableSampler
		randomness uint64
		tracestate string
		want       string
	}{
		{"root sampled sets th", ComposableProbability(0.25), sample, "", "ot=th:c"},
		{"root dropped sets nothing", ComposableProbability(0.25), drop, "", ""},
		{"AlwaysOn sets th:0", ComposableAlwaysOn(), sample, "vendor=v", "ot=th:0,vendor=v"},
		{"sampled replaces th and keeps other sub-keys", ComposableProbability(0.25), sample, "ot=rv:ffffffffffffff;th:8;k1:13,vendor=v", "ot=th:c;rv:ffffffffffffff;k1:13,vendor=v"},
		{"sampled replaces invalid th", ComposableProbability(0.25), sample, "ot=th:XYZ;k1:13", "ot=th:c;k1:13"},
		{"dropped removes th and keeps rv", ComposableProbability(0.25), drop, "ot=th:8;rv:00000000000000,vendor=v", "ot=rv:00000000000000,vendor=v"},
		{"dropped removes last th", ComposableProbability(0.25), drop, "ot=k1:13;th:8", "ot=k1:13"},
		{"dropped removes ot when th was its only sub-key", ComposableAlwaysOff(), sample, "ot=th:8,vendor=v", "vendor=v"},
		{"unreliable intent removes th when sampled", intentSampler{HasThreshold: true, Threshold: 0}, sample, "ot=th:8;k1:13", "ot=k1:13"},
		{"key ending in th is kept", ComposableAlwaysOff(), sample, "ot=path:0;th:8", "ot=path:0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := CompositeSampler(
				tc.sampler,
			).ShouldSample(samplingParams(t, traceIDWithRandomness(tc.randomness), tc.tracestate))
			assert.Equal(t, tc.want, got.Tracestate.String())
		})
	}
}

func TestCompositeSamplerProviders(t *testing.T) {
	attrs := []attribute.KeyValue{attribute.String("k", "v")}
	var gotDecision sdktrace.SamplingDecision
	var gotParent string
	newSampler := func(threshold uint64) sdktrace.Sampler {
		return CompositeSampler(intentSampler{
			HasThreshold:          true,
			Threshold:             threshold,
			AdjustedCountReliable: true,
			Attributes:            func() []attribute.KeyValue { return attrs },
			TraceState: func(ts trace.TraceState, d sdktrace.SamplingDecision) trace.TraceState {
				gotParent, gotDecision = ts.String(), d
				ts, err := ts.Insert("vendor", "new")
				require.NoError(t, err)
				return ts
			},
		})
	}
	params := samplingParams(t, traceIDWithRandomness(0x80000000000000), "ot=th:8;rv:80000000000000,vendor=old")

	sampled := newSampler(0x40000000000000).ShouldSample(params)
	assert.Equal(t, sdktrace.RecordAndSample, sampled.Decision)
	assert.Equal(t, attrs, sampled.Attributes)
	assert.Equal(t, "ot=th:8;rv:80000000000000,vendor=old", gotParent)
	assert.Equal(t, sdktrace.RecordAndSample, gotDecision)
	assert.Equal(t, "ot=th:4;rv:80000000000000,vendor=new", sampled.Tracestate.String())

	dropped := newSampler(0xc0000000000000).ShouldSample(params)
	assert.Equal(t, sdktrace.Drop, dropped.Decision)
	assert.Nil(t, dropped.Attributes)
	assert.Equal(t, sdktrace.Drop, gotDecision)
	assert.Equal(t, "ot=rv:80000000000000,vendor=new", dropped.Tracestate.String())
}

func TestCompositeSamplerUnreliableUsesNewRandomness(t *testing.T) {
	// The trace randomness is the largest value, which samples at any
	// threshold. With an unreliable intent the decision must not use it.
	sampler := CompositeSampler(intentSampler{HasThreshold: true, Threshold: maxAdjustedCount - 1})
	params := samplingParams(t, traceIDWithRandomness(randomnessMask), "")
	var dropped bool
	for range 100 {
		dropped = dropped || sampler.ShouldSample(params).Decision == sdktrace.Drop
	}
	assert.True(t, dropped, "unreliable intent sampled every span at threshold 2^56-1")
}

func TestCompositeSamplerReportsTracestateErrorOnce(t *testing.T) {
	prev := otel.GetErrorHandler()
	t.Cleanup(func() { otel.SetErrorHandler(prev) })
	var handled int
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(error) { handled++ }))

	// Adding "th:ffffffffffffff;" to a 250-byte ot value exceeds the W3C
	// 256-byte limit, so the span is sampled without a threshold.
	long := "k1:" + strings.Repeat("a", 244)
	sampler := CompositeSampler(
		intentSampler{HasThreshold: true, Threshold: maxAdjustedCount - 1, AdjustedCountReliable: true},
	)
	for range 3 {
		got := sampler.ShouldSample(samplingParams(t, traceIDWithRandomness(randomnessMask), "ot="+long))
		assert.Equal(t, sdktrace.RecordAndSample, got.Decision)
		assert.Equal(t, long, got.Tracestate.Get("ot"))

		got = sampler.ShouldSample(samplingParams(t, traceIDWithRandomness(randomnessMask), "ot=th:8;"+long))
		assert.Equal(t, sdktrace.RecordAndSample, got.Decision)
		assert.Equal(t, long, got.Tracestate.Get("ot"), "stale threshold must be removed")
	}
	assert.Equal(t, 1, handled)
}

func TestCompositeProbabilityMatchesProbabilitySampler(t *testing.T) {
	// Spans sampled by ProbabilitySampler and by
	// CompositeSampler(ComposableProbability) with the same ratio are the
	// same, so both can be mixed in one trace.
	rng := mrand.New(mrand.NewSource(1))
	for _, ratio := range []float64{1, 0.5, 1. / 3, 0.01, 0x1p-20} {
		ps := ProbabilitySampler(ratio)
		cs := CompositeSampler(ComposableProbability(ratio))
		for range 1000 {
			var tid trace.TraceID
			_, _ = rng.Read(tid[:])
			p := samplingParams(t, tid, "")
			want, got := ps.ShouldSample(p), cs.ShouldSample(p)
			require.Equal(t, want.Decision, got.Decision, "ratio %g, trace ID %s", ratio, tid)
			require.Equal(t, want.Tracestate.String(), got.Tracestate.String(), "ratio %g, trace ID %s", ratio, tid)
		}
	}
}

func TestRemoveTraceStateThKeyValue(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"", ""},
		{"th:8", ""},
		{"th:8;rv:0123456789abcd", "rv:0123456789abcd"},
		{"rv:0123456789abcd;th:8", "rv:0123456789abcd"},
		{"rv:0123456789abcd;th:8;k1:13", "rv:0123456789abcd;k1:13"},
		{"path:0;rv:0123456789abcd", "path:0;rv:0123456789abcd"},
	} {
		t.Run(tc.in, func(t *testing.T) {
			assert.Equal(t, tc.want, removeTraceStateThKeyValue(tc.in))
		})
	}
}

func TestEncodeThreshold(t *testing.T) {
	// Examples from the OpenTelemetry tracestate handling specification.
	for _, tc := range []struct {
		threshold uint64
		want      string
	}{
		{0, "0"},
		{0xc0000000000000, "c"},
		{0x80000000000000, "8"},
		{0xfd70a400000000, "fd70a4"},
		{0x0000000000000f, "0000000000000f"},
		{maxAdjustedCount - 1, "ffffffffffffff"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			assert.Equal(t, tc.want, encodeThreshold(tc.threshold))
		})
	}
}

func BenchmarkCompositeSamplerShouldSample(b *testing.B) {
	parent := func(tracestate string) sdktrace.SamplingParameters {
		ts, err := trace.ParseTraceState(tracestate)
		require.NoError(b, err)
		tid := traceIDWithRandomness(0x80000000000000)
		return sdktrace.SamplingParameters{
			TraceID: tid,
			ParentContext: trace.ContextWithSpanContext(b.Context(), trace.NewSpanContext(trace.SpanContextConfig{
				TraceID:    tid,
				SpanID:     trace.SpanID{0x01},
				TraceFlags: trace.FlagsSampled,
				TraceState: ts,
			})),
		}
	}
	params := map[string]sdktrace.SamplingParameters{
		"root sampled": {ParentContext: b.Context(), TraceID: traceIDWithRandomness(0x80000000000000)},
		"root dropped": {ParentContext: b.Context(), TraceID: traceIDWithRandomness(0x7fffffffffffff)},
		"same th":      parent("ot=th:8;rv:80000000000000,vendor=value"),
		"new th":       parent("ot=th:0;rv:80000000000000,vendor=value"),
	}
	samplers := map[string]sdktrace.Sampler{
		"ProbabilitySampler": ProbabilitySampler(0.5),
		"CompositeSampler":   CompositeSampler(ComposableProbability(0.5)),
	}
	for sName, s := range samplers {
		for pName, p := range params {
			b.Run(sName+"/"+pName, func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					_ = s.ShouldSample(p)
				}
			})
		}
	}
}
