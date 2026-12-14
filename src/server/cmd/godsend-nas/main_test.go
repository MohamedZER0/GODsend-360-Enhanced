//go:build linux

package main

import "testing"

func TestTransportPolicy(t *testing.T) {
	for _, tc := range []struct {
		addr, origin, cert, key string
		local, ok               bool
	}{
		{":8080", "https://library.test", "cert", "key", false, true},
		{":8080", "http://library.test", "cert", "key", false, false},
		{":8080", "https://library.test", "", "", false, false},
		{":8080", "http://127.0.0.1:8080", "", "", true, false},
		{"127.0.0.1:8080", "http://127.0.0.1:8080", "", "", true, true},
		{"127.0.0.1:8080", "http://library.test", "", "", true, false},
		{"127.0.0.1:8080", "http://127.0.0.1:8080", "", "", false, false},
		{":8080", "https://library.test/path", "cert", "key", false, false},
	} {
		if validTransport(tc.addr, tc.origin, tc.cert, tc.key, tc.local) != tc.ok {
			t.Errorf("unexpected policy %+v", tc)
		}
	}
}
