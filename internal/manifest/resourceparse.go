package manifest

import (
	"strconv"
	"strings"
)

// parseMemoryBytes parses Kubernetes-style memory quantities ("512Mi",
// "1Gi", "256M", or a plain byte count) into bytes. Returns ok=false for
// empty or unparseable input — callers should treat that as "no limit",
// not an error.
func parseMemoryBytes(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}

	multipliers := []struct {
		suffix string
		factor int64
	}{
		{"Ki", 1024},
		{"Mi", 1024 * 1024},
		{"Gi", 1024 * 1024 * 1024},
		{"Ti", 1024 * 1024 * 1024 * 1024},
		{"K", 1000},
		{"M", 1000 * 1000},
		{"G", 1000 * 1000 * 1000},
		{"T", 1000 * 1000 * 1000 * 1000},
	}

	for _, m := range multipliers {
		if strings.HasSuffix(s, m.suffix) {
			numPart := strings.TrimSuffix(s, m.suffix)
			n, err := strconv.ParseFloat(numPart, 64)
			if err != nil {
				return 0, false
			}
			return int64(n * float64(m.factor)), true
		}
	}

	// No recognized suffix — treat as a plain byte count.
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// parseCPUShares parses a CPU quantity ("0.5", "1", "500m" — Kubernetes
// millicore notation) into fractional cores. Returns ok=false for empty or
// unparseable input.
func parseCPUShares(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	if strings.HasSuffix(s, "m") {
		n, err := strconv.ParseFloat(strings.TrimSuffix(s, "m"), 64)
		if err != nil {
			return 0, false
		}
		return n / 1000, true
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}
