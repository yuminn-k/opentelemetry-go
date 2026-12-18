// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package x

import (
	"encoding/binary"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel/trace"
)

// insertOrUpdateTraceStateThKeyValue inserts or updates the threshold (th) key-value
// in the OTel tracestate "ot" field.
func insertOrUpdateTraceStateThKeyValue(existingOtts, thkv string) string {
	if existingOtts == "" {
		return thkv
	}

	start := -1
	var end int
	if strings.HasPrefix(existingOtts, "th:") {
		start = 0
	} else if idx := strings.Index(existingOtts, ";th:"); idx != -1 {
		start = idx + 1
	}
	if start == -1 {
		return thkv + ";" + existingOtts
	}

	for end = start; end < len(existingOtts); end++ {
		if existingOtts[end] == ';' {
			end++
			break
		}
	}

	if end == len(existingOtts) {
		return strings.TrimSuffix(thkv+";"+existingOtts[0:start], ";")
	}
	return thkv + ";" + existingOtts[0:start] + existingOtts[end:]
}

// tracestateRandomness determines whether there is a randomness "rv" sub-key in
// otts (the top-level OTel tracestate field). If present, "rv" is a 56-bit
// unsigned integer, encoded in 14 hex digits.
func tracestateRandomness(otts string) (randomness uint64, hasRandomness bool) {
	var start int
	if strings.HasPrefix(otts, "rv:") {
		start = 3
	} else if idx := strings.Index(otts, ";rv:"); idx != -1 {
		start = idx + 4
	} else {
		return 0, false
	}

	if len(otts) < start+14 || (len(otts) > start+14 && otts[start+14] != ';') {
		return 0, false
	}

	rvStr := otts[start : start+14]
	for i := range len(rvStr) {
		c := rvStr[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return 0, false
		}
	}

	rv, err := strconv.ParseUint(rvStr, 16, 56)
	if err != nil {
		return 0, false
	}
	randomness = rv
	hasRandomness = true
	return randomness, hasRandomness
}

// removeTraceStateThKeyValue removes the threshold (th) key-value from the
// OTel tracestate "ot" field.
func removeTraceStateThKeyValue(otts string) string {
	start := -1
	if strings.HasPrefix(otts, "th:") {
		start = 0
	} else if idx := strings.Index(otts, ";th:"); idx != -1 {
		start = idx + 1
	}
	if start == -1 {
		return otts
	}
	if n := strings.IndexByte(otts[start:], ';'); n != -1 {
		return otts[:start] + otts[start+n+1:]
	}
	if start == 0 {
		return ""
	}
	return otts[:start-1]
}

// encodeThreshold returns the th-value of threshold, a rejection threshold
// in [0, 2^56), with trailing zeros removed.
func encodeThreshold(threshold uint64) string {
	if threshold == 0 {
		return "0"
	}
	return strings.TrimRight(strconv.FormatUint(maxAdjustedCount+threshold, 16)[1:], "0")
}

// traceRandomness returns the explicit randomness value of otts, or the least
// significant 56 bits of traceID when otts has none. The trace ID is presumed
// to be random even without the random flag set.
func traceRandomness(otts string, traceID trace.TraceID) uint64 {
	if r, ok := tracestateRandomness(otts); ok {
		return r
	}
	return binary.BigEndian.Uint64(traceID[8:16]) & randomnessMask
}
