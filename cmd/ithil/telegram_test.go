package main

import (
	"strings"
	"testing"
)

func TestCmdTelegramArgValidation(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{name: "no args", args: nil, want: "usage:"},
		{name: "unknown subcommand", args: []string{"nope"}, want: "usage:"},
		{name: "status extra arg", args: []string{"status", "extra"}, want: "usage:"},
		{name: "off extra arg", args: []string{"off", "extra"}, want: "usage:"},
		{name: "setup missing owner", args: []string{"setup", "-500"}, want: "usage:"},
		{name: "setup negative owner", args: []string{"setup", "-500", "-77"}, want: "Telegram numeric IDs"},
		{name: "setup unknown flag", args: []string{"setup", "-500", "77", "--no-approval"}, want: "unknown flag"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := cmdTelegram(tc.args)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("cmdTelegram(%v) = %v, want error containing %q", tc.args, err, tc.want)
			}
		})
	}
}
