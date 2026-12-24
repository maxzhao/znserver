package main

import "testing"

func TestBindIsLoopbackTreatsEmptyHostAsNonLoopback(t *testing.T) {
	cases := []struct {
		bind string
		want bool
	}{
		{":7878", false},
		{"0.0.0.0:7878", false},
		{"[::]:7878", false},
		{"127.0.0.1:7878", true},
		{"[::1]:7878", true},
		{"localhost:7878", true},
	}

	for _, tc := range cases {
		if got := bindIsLoopback(tc.bind); got != tc.want {
			t.Fatalf("bindIsLoopback(%q) = %v, want %v", tc.bind, got, tc.want)
		}
	}
}

func TestParseCLIArgsDataDir(t *testing.T) {
	dir, proto, err := parseCLIArgs([]string{"--data-dir", "/tmp/maxa-data"})
	if err != nil || proto || dir != "/tmp/maxa-data" {
		t.Fatalf("unexpected parse result: dir=%q proto=%v err=%v", dir, proto, err)
	}
	dir, proto, err = parseCLIArgs([]string{"--data-dir=/tmp/maxa-eq"})
	if err != nil || proto || dir != "/tmp/maxa-eq" {
		t.Fatalf("unexpected parse result: dir=%q proto=%v err=%v", dir, proto, err)
	}
	if _, _, err := parseCLIArgs([]string{"--data-dir"}); err == nil {
		t.Fatal("expected error when --data-dir value is missing")
	}
	_, proto, err = parseCLIArgs([]string{"--host-protocol"})
	if err != nil || !proto {
		t.Fatalf("expected --host-protocol true, got proto=%v err=%v", proto, err)
	}
}
