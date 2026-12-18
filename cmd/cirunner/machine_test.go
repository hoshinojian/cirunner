package main

import (
	"strings"
	"testing"
)

func TestMachineArgs(t *testing.T) {
	for _, tc := range []struct {
		sub, args string
		lines     int
		action    string
	}{
		{"diag", "--lines 17 --json", 17, ""}, {"diag", "--json --lines=17", 17, ""},
		{"act", "restart-runner --json", 200, "restart-runner"}, {"act", "--json restart-runner", 200, "restart-runner"},
	} {
		opts, err := parseMachineArgs(tc.sub, strings.Fields(tc.args))
		if err != nil || !opts.json || opts.lines != tc.lines || opts.action != tc.action {
			t.Errorf("%s %s: %+v, %v", tc.sub, tc.args, opts, err)
		}
	}
	for _, args := range []string{"diag --lines 0", "diag --lines -1", "diag --lines", "health extra", "act stop-runner extra", "act --lines=2 stop-runner"} {
		a := strings.Fields(args)
		if _, err := parseMachineArgs(a[0], a[1:]); err == nil {
			t.Errorf("应拒绝 %s", args)
		}
	}
}
