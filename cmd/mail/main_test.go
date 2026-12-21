package main

import "testing"

func TestListenLogAddressReflectsActualHost(t *testing.T) {
	cases := []struct {
		host string
		port int
		want string
	}{
		{"127.0.0.1", 8080, "127.0.0.1:8080"},
		{"0.0.0.0", 8080, "0.0.0.0:8080"},
		{"::", 8080, "[::]:8080"},
		{"", 8080, ":8080"},
	}
	for _, tc := range cases {
		if got := listenLogAddress(tc.host, tc.port); got != tc.want {
			t.Errorf("listenLogAddress(%q, %d) = %q, want %q", tc.host, tc.port, got, tc.want)
		}
	}
}
