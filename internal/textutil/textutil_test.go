// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

package textutil

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// Truncate never splits a rune: json/v2 refuses to marshal invalid UTF-8.
func TestTruncateRuneBoundary(t *testing.T) {
	for _, tc := range []struct {
		in   string
		n    int
		want string
	}{
		{strings.Repeat("a", 299) + "—x", 300, strings.Repeat("a", 299) + "…"}, // em dash straddles byte 300
		{"short", 300, "short"},
		{"——", 1, "…"},
		{"abcdef", 3, "abc…"},
	} {
		got := Truncate(tc.in, tc.n)
		if got != tc.want || !utf8.ValidString(got) {
			t.Errorf("Truncate(%q, %d) = %q, want %q", tc.in, tc.n, got, tc.want)
		}
	}
}

// RandHex gives 2n lower-case hex characters, different every call.
func TestRandHex(t *testing.T) {
	seen := map[string]bool{}
	for range 100 {
		s := RandHex(12)
		if len(s) != 24 || strings.Trim(s, "0123456789abcdef") != "" || seen[s] {
			t.Fatalf("RandHex(12) = %q (dup %v)", s, seen[s])
		}
		seen[s] = true
	}
	if RandHex(0) != "" {
		t.Fatal("RandHex(0) not empty")
	}
}
