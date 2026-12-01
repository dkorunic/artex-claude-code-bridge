// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

// Package textutil holds small string helpers shared by the bridge's packages.
package textutil

import (
	"crypto/rand"
	"encoding/hex"
	"unicode/utf8"
)

// Truncate cuts s to at most n bytes, marking a cut with an ellipsis. It cuts
// on a UTF-8 rune boundary: a split rune would be invalid UTF-8, which
// encoding/json/v2 refuses to marshal (failing the round or the response).
func Truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}

	return s[:n] + "…"
}

// RandHex returns n random bytes from crypto/rand, hex-encoded.
func RandHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)

	return hex.EncodeToString(b)
}
