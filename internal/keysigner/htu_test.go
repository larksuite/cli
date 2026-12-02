// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package keysigner

import "testing"

func TestNormalizeHTUPreservesResourceIdentity(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"https://EXAMPLE.com:443", "https://example.com/"},
		{"http://example.com:80/A//B/", "http://example.com/A//B/"},
		{"https://example.com:8443/A?x=1#f", "https://example.com:8443/A"},
		{"https://example.com/a/%2e%2e/b/%2f/%3f/%23", "https://example.com/b/%2F/%3F/%23"},
		{"https://example.com/a/b/..", "https://example.com/a/"},
		{"https://example.com/../../x", "https://example.com/x"},
		{"https://example.com/%41%7a%30%2d%2e%5f%7e", "https://example.com/Az0-._~"},
		{"https://[2001:DB8::1]:443/a", "https://[2001:db8::1]/a"},
		{"https://[2001:db8::1]:8443/a", "https://[2001:db8::1]:8443/a"},
		{"https://example.com/a%252Fb", "https://example.com/a%252Fb"},
	} {
		got, err := NormalizeHTU(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("%q => %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
	for _, raw := range []string{"", "/relative", "https:///missing-host", "https://user:pass@example.com/a", "ftp://example.com/a", "https://example.com/%zz", "https://example.com:bad/a"} {
		if _, err := NormalizeHTU(raw); err == nil {
			t.Errorf("accepted unsafe URL %q", raw)
		}
	}
}
