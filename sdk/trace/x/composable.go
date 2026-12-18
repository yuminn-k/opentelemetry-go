// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package x

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"sync"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// ComposableSamplingParameters are the arguments passed to a
// [ComposableSampler]. They are the [sdktrace.SamplingParameters] without
// the trace ID, so that a ComposableSampler cannot base its intent on the
// trace randomness.
//
// ComposableSamplers must not modify the parameters.
type ComposableSamplingParameters struct {
	ParentContext context.Context
	Name          string
	Kind          trace.SpanKind
	Attributes    []attribute.KeyValue
	Links         []trace.Link
}

// SamplingIntent is the preference of a [ComposableSampler] for sampling a
// span. The zero value is an intent to drop the span.
type SamplingIntent struct {
	// HasThreshold reports whether Threshold is set. Without a threshold
	// the span is dropped.
	HasThreshold bool
	// Threshold is the rejection threshold in [0, 2^56). A span is sampled
	// when its 56-bit randomness value is greater than or equal to it, so 0
	// samples every span. A value of 2^56 or more drops the span.
	Threshold uint64
	// AdjustedCountReliable reports whether Threshold can be used to
	// estimate the adjusted count of the span. When false, the decision
	// uses new randomness and the threshold is removed from the
	// tracestate.
	AdjustedCountReliable bool
	// Attributes, if not nil, returns the attributes to add to the span
	// when it is sampled.
	Attributes func() []attribute.KeyValue
	// TraceState, if not nil, returns the tracestate for the span from the
	// parent tracestate and the final decision. It must not modify the
	// "ot" entry.
	TraceState func(trace.TraceState, sdktrace.SamplingDecision) trace.TraceState
}

// ComposableSampler states a [SamplingIntent] for a span instead of a final
// decision, so that several samplers can be combined. Use
// [CompositeSampler] to make a [sdktrace.Sampler] from a ComposableSampler.
type ComposableSampler interface {
	// GetSamplingIntent returns the intent of the sampler for a span.
	GetSamplingIntent(ComposableSamplingParameters) SamplingIntent

	// Description returns information describing the sampler.
	Description() string
}

// CompositeSampler returns a [sdktrace.Sampler] that makes its decision
// from the [SamplingIntent] of delegate, and records the threshold in the
// "th" sub-key of the "ot" tracestate entry.
//
// If delegate is nil, [ComposableAlwaysOff] is used.
func CompositeSampler(delegate ComposableSampler) sdktrace.Sampler {
	if delegate == nil {
		delegate = ComposableAlwaysOff()
	}
	return &compositeSampler{delegate: delegate}
}

type compositeSampler struct {
	delegate ComposableSampler

	// errOnce reports a tracestate update error only once, as it would
	// otherwise be reported for every sampling decision.
	errOnce sync.Once
}

// ShouldSample implements sdktrace.Sampler.
func (c *compositeSampler) ShouldSample(p sdktrace.SamplingParameters) sdktrace.SamplingResult {
	intent := c.delegate.GetSamplingIntent(ComposableSamplingParameters{
		ParentContext: p.ParentContext,
		Name:          p.Name,
		Kind:          p.Kind,
		Attributes:    p.Attributes,
		Links:         p.Links,
	})

	state := trace.SpanContextFromContext(p.ParentContext).TraceState()
	otts := state.Get("ot")

	decision := sdktrace.Drop
	if intent.HasThreshold && intent.Threshold < maxAdjustedCount {
		var randomness uint64
		if intent.AdjustedCountReliable {
			randomness = traceRandomness(otts, p.TraceID)
		} else {
			randomness = rand.Uint64() & randomnessMask
		}
		if randomness >= intent.Threshold {
			decision = sdktrace.RecordAndSample
		}
	}
	sampled := decision == sdktrace.RecordAndSample

	if intent.TraceState != nil {
		state = intent.TraceState(state, decision)
	}

	// A threshold is only kept when it describes the sampling probability
	// of a sampled span. Otherwise the probability is unknown.
	withoutTh := removeTraceStateThKeyValue(otts)
	newOtts := withoutTh
	if sampled && intent.AdjustedCountReliable {
		newOtts = insertOrUpdateTraceStateThKeyValue(otts, "th:"+encodeThreshold(intent.Threshold))
	}
	ts, err := setOTelTraceState(state, otts, newOtts)
	if err != nil {
		c.errOnce.Do(func() {
			otel.Handle(fmt.Errorf("could not update tracestate: %w", err))
		})
		if ts, err = setOTelTraceState(state, otts, withoutTh); err != nil {
			ts = state
		}
	}

	var attrs []attribute.KeyValue
	if sampled && intent.Attributes != nil {
		attrs = intent.Attributes()
	}
	return sdktrace.SamplingResult{Decision: decision, Attributes: attrs, Tracestate: ts}
}

// Description implements sdktrace.Sampler.
func (c *compositeSampler) Description() string {
	return "CompositeSampler{" + c.delegate.Description() + "}"
}

// setOTelTraceState replaces the "ot" entry of state, currently otts, with
// newOtts. An empty newOtts deletes the entry.
func setOTelTraceState(state trace.TraceState, otts, newOtts string) (trace.TraceState, error) {
	switch newOtts {
	case otts:
		return state, nil
	case "":
		return state.Delete("ot"), nil
	}
	return state.Insert("ot", newOtts)
}

// ComposableAlwaysOn returns a [ComposableSampler] that samples every span
// with a reliable adjusted count of 1.
func ComposableAlwaysOn() ComposableSampler { return composableAlwaysOn{} }

type composableAlwaysOn struct{}

func (composableAlwaysOn) GetSamplingIntent(ComposableSamplingParameters) SamplingIntent {
	return SamplingIntent{HasThreshold: true, Threshold: 0, AdjustedCountReliable: true}
}

func (composableAlwaysOn) Description() string { return "ComposableAlwaysOn" }

// ComposableAlwaysOff returns a [ComposableSampler] that drops every span.
func ComposableAlwaysOff() ComposableSampler { return composableAlwaysOff{} }

type composableAlwaysOff struct{}

func (composableAlwaysOff) GetSamplingIntent(ComposableSamplingParameters) SamplingIntent {
	return SamplingIntent{}
}

func (composableAlwaysOff) Description() string { return "ComposableAlwaysOff" }

// ComposableProbability returns a [ComposableSampler] that samples spans
// consistently with the given ratio, in [2^-56, 1]. A ratio of 1 or more
// samples every span. A ratio below 2^-56, including 0 and NaN, cannot be
// represented as a threshold, and [ComposableAlwaysOff] is returned.
func ComposableProbability(ratio float64) ComposableSampler {
	if math.IsNaN(ratio) || ratio < probabilityZeroThreshold {
		return ComposableAlwaysOff()
	}
	if ratio >= 1 {
		return composableProbability{description: "ComposableProbability{1}"}
	}
	return composableProbability{
		threshold:   probabilityToThreshold(ratio),
		description: fmt.Sprintf("ComposableProbability{%g}", ratio),
	}
}

type composableProbability struct {
	threshold   uint64
	description string
}

func (s composableProbability) GetSamplingIntent(ComposableSamplingParameters) SamplingIntent {
	return SamplingIntent{HasThreshold: true, Threshold: s.threshold, AdjustedCountReliable: true}
}

func (s composableProbability) Description() string { return s.description }
