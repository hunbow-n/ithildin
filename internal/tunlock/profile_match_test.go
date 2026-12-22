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
		{"AWDL enabled locally", saved + "\nALLOW_AWDL=yes", true},
		{"new local setting", saved + "\nALLOW_OTHER=yes", true},
		{"locale edit", saved + "\nRUN_LOCALE=en_US.UTF-8", true},
		{"different country", saved + "\nEXPECTED_COUNTRY=US", false},
		{"different SSH entry", saved + "\nSSH_HOST=198.51.100.7", false},
		{"different AI ranges", saved + "\nAI_NETS=203.0.113.0/24", false},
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
