// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Package x contains experimental trace features.
package x

import (
	"fmt"
	"math"
	"sync"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

const (
	// defaultSamplingPrecision is the default precision for threshold encoding.
	defaultSamplingPrecision = 4
	maxAdjustedCount         = 1 << 56
	// randomnessMask masks the least significant 56 bits of the trace ID per
	// W3C Trace Context Level 2 Random Trace ID Flag.
	// https://www.w3.org/TR/trace-context-2/#random-trace-id-flag
	randomnessMask = maxAdjustedCount - 1

	probabilityZeroThreshold = 1 / float64(maxAdjustedCount)
)

// probabilitySampler is the sdktrace.Sampler implementation used by
// ProbabilitySampler.
type probabilitySampler struct {
	threshold   uint64
	thkv        string
	description string

	// combineErrOnce ensures the error from combining the tracestate is
	// handled only once. Reporting the same error for every sampling
	// decision is redundant and can grow logs without bound.
	combineErrOnce sync.Once
}

// ShouldSample implements sdktrace.Sampler.
func (ps *probabilitySampler) ShouldSample(p sdktrace.SamplingParameters) sdktrace.SamplingResult {
	psc := trace.SpanContextFromContext(p.ParentContext)
	state := psc.TraceState()

	existingOtts := state.Get("ot")

	if ps.threshold > traceRandomness(existingOtts, p.TraceID) {
		return sdktrace.SamplingResult{
			Decision:   sdktrace.Drop,
			Tracestate: state,
		}
	}

	newOtts := insertOrUpdateTraceStateThKeyValue(existingOtts, ps.thkv)

	if newOtts == "" {
		state = state.Delete("ot")
		return sdktrace.SamplingResult{Decision: sdktrace.RecordAndSample, Tracestate: state}
	}

	if existingOtts == newOtts {
		return sdktrace.SamplingResult{Decision: sdktrace.RecordAndSample, Tracestate: state}
	}

	combined, err := state.Insert("ot", newOtts)
	if err != nil {
		// This can happen when the incoming "ot" entry is invalid, for
		// example when combining it with the threshold would exceed the
		// maximum length of a tracestate value.
		ps.combineErrOnce.Do(func() {
			otel.Handle(fmt.Errorf("could not combine tracestate: %w", err))
		})
		return sdktrace.SamplingResult{Decision: sdktrace.RecordAndSample, Tracestate: state}
	}
	return sdktrace.SamplingResult{Decision: sdktrace.RecordAndSample, Tracestate: combined}
}

// Description implements sdktrace.Sampler.
func (ps *probabilitySampler) Description() string {
	return ps.description
}

// ProbabilitySampler samples a trace with a given probability. Probabilities >= 1 will
// always sample. Probabilities < 0 are treated as zero. To respect the parent
// trace's SampledFlag, ProbabilitySampler should be used as a
// delegate of a ParentBased sampler.
//
//nolint:revive // revive complains about stutter of `x.ProbabilitySampler`
func ProbabilitySampler(probability float64) sdktrace.Sampler {
	if probability >= 1.0 {
		return &probabilitySampler{
			threshold:   0,
			thkv:        "th:0",
			description: "ProbabilitySampler{1}",
		}
	}
	if math.IsNaN(probability) || probability < probabilityZeroThreshold {
		return sdktrace.NeverSample()
	}

	threshold := probabilityToThreshold(probability)
	return &probabilitySampler{
		threshold:   threshold,
		thkv:        "th:" + encodeThreshold(threshold),
		description: fmt.Sprintf("ProbabilitySampler{%g}", probability),
	}
}

// probabilityToThreshold returns the rejection threshold for a probability in
// [2^-56, 1), rounded to the precision used when it is encoded.
func probabilityToThreshold(probability float64) uint64 {
	const (
		maxp  = 14
		defp  = defaultSamplingPrecision
		hbits = 4
	)
	_, expF := math.Frexp(probability)
	_, expR := math.Frexp(1 - probability)
	precision := min(maxp, max(defp+expF/-hbits, defp+expR/-hbits))

	scaled := uint64(math.Round(probability * float64(maxAdjustedCount)))
	threshold := maxAdjustedCount - scaled

	if shift := hbits * (maxp - precision); shift != 0 {
		half := uint64(1) << (shift - 1)
		threshold += half
		threshold >>= shift
		threshold <<= shift
	}
	return threshold
}
