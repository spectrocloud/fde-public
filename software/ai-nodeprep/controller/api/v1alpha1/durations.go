package v1alpha1

import (
	"fmt"
	"strings"
	"time"
)

// parseOptionalDuration parses a Go duration string from a policy field.
// Empty means zero (behavior unchanged); a negative or malformed value is an
// error so a safety setting is never silently ignored.
func parseOptionalDuration(field, raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s: %q is not a Go duration (e.g. \"5m\", \"1h30m\")", field, raw)
	}
	if d < 0 {
		return 0, fmt.Errorf("%s: %q must not be negative", field, raw)
	}
	return d, nil
}

// RebootDelayDuration is the inter-node stabilization delay for serialized
// reboots (policy.rebootDelay).
func (p PolicySpec) RebootDelayDuration() (time.Duration, error) {
	return parseOptionalDuration("policy.rebootDelay", p.RebootDelay)
}

// DrainTimeoutDuration is the maximum pre-reboot drain wait (policy.drainTimeout).
// Zero means wait indefinitely.
func (p PolicySpec) DrainTimeoutDuration() (time.Duration, error) {
	return parseOptionalDuration("policy.drainTimeout", p.DrainTimeout)
}
