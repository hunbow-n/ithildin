package main

import "testing"

func TestFormatApproval(t *testing.T) {
	tests := []struct {
		name       string
		kind, mode string
		writeTools []string
		readTools  []string
		want       string
	}{
		{name: "builtin", kind: "builtin", mode: "", writeTools: []string{"remember"}, want: "-"},
		{name: "none_plain", kind: "stdio", mode: "none", want: "none"},
		{name: "writes_plain", kind: "http", mode: "writes", want: "writes"},
		{name: "all_plain", kind: "stdio", mode: "all", want: "all"},
		{name: "none_with_write_override", kind: "stdio", mode: "none", writeTools: []string{"send"}, want: "none (+1 ask)"},
		{name: "all_with_read_override", kind: "stdio", mode: "all", readTools: []string{"list"}, want: "all (-1 skip)"},
		{name: "writes_with_both_and_overlap", kind: "http", mode: "writes", writeTools: []string{"sync", "both"}, readTools: []string{"both", "ping"}, want: "writes (+1 ask, -2 skip)"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatApproval(tc.kind, tc.mode, tc.writeTools, tc.readTools); got != tc.want {
				t.Fatalf("formatApproval(%q, %q, %v, %v) = %q, want %q", tc.kind, tc.mode, tc.writeTools, tc.readTools, got, tc.want)
			}
		})
	}
}
