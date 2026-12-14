package v1alpha1

import "testing"

func TestPolicyDurations(t *testing.T) {
	p := PolicySpec{RebootDelay: "5m", DrainTimeout: "1h30m"}
	if d, err := p.RebootDelayDuration(); err != nil || d.Minutes() != 5 {
		t.Fatalf("rebootDelay = %v,%v", d, err)
	}
	if d, err := p.DrainTimeoutDuration(); err != nil || d.Hours() != 1.5 {
		t.Fatalf("drainTimeout = %v,%v", d, err)
	}
	empty := PolicySpec{}
	if d, err := empty.RebootDelayDuration(); err != nil || d != 0 {
		t.Fatalf("empty rebootDelay = %v,%v", d, err)
	}
	bad := PolicySpec{RebootDelay: "soon", DrainTimeout: "-1m"}
	if _, err := bad.RebootDelayDuration(); err == nil {
		t.Fatal("invalid rebootDelay must error")
	}
	if _, err := bad.DrainTimeoutDuration(); err == nil {
		t.Fatal("negative drainTimeout must error")
	}
}
