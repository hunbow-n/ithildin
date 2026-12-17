package tunlock

import "testing"

func TestSameProfile(t *testing.T) {
	saved := EffectiveConfig("EXPECTED_EGRESS=192.0.2.1\nBYPASS_NETS=10.0.0.0/8\nPF_ANCHOR=tunlock")
	for _, tt := range []struct {
		name   string
		config EffectiveConfig
		want   bool
	}{
		{"route edit", "EXPECTED_EGRESS=192.0.2.1\nBYPASS_NETS=10.1.0.0/16\nPF_ANCHOR=tunlock", true},
		{"different exit", "EXPECTED_EGRESS=192.0.2.2\nBYPASS_NETS=10.0.0.0/8\nPF_ANCHOR=tunlock", false},
		{"different firewall anchor", "EXPECTED_EGRESS=192.0.2.1\nBYPASS_NETS=10.0.0.0/8\nPF_ANCHOR=other", false},
		{"different DNS", "EXPECTED_EGRESS=192.0.2.1\nBYPASS_NETS=10.0.0.0/8\nPF_ANCHOR=tunlock\nBYPASS_DNS=example.test=10.0.0.1", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := saved.SameProfile(tt.config); got != tt.want {
				t.Errorf("SameProfile = %v, want %v", got, tt.want)
			}
		})
	}
}
