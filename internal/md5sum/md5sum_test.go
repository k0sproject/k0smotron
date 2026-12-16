/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package md5sum

import (
	"crypto/md5" //nolint:gosec // reference implementation for the test only
	"encoding/hex"
	"math/rand"
	"testing"
)

func TestRFC1321Vectors(t *testing.T) {
	vectors := map[string]string{
		"":                           "d41d8cd98f00b204e9800998ecf8427e",
		"a":                          "0cc175b9c0f1b6a831c399e269772661",
		"abc":                        "900150983cd24fb0d6963f7d28e17f72",
		"message digest":             "f96b697d7cb7938d525a2f31aaf161d0",
		"abcdefghijklmnopqrstuvwxyz": "c3fcd3d76192e4007dfb496cca67e13b",
		"12345678901234567890123456789012345678901234567890123456789012345678901234567890": "57edf4a22be3c955ac49da2e2107b67a",
	}
	for in, want := range vectors {
		got := Sum([]byte(in))
		if hex.EncodeToString(got[:]) != want {
			t.Errorf("Sum(%q) = %x, want %s", in, got, want)
		}
	}
}

// TestMatchesCryptoMD5 runs only where crypto/md5 works (non-FIPS-strict builds).
func TestMatchesCryptoMD5(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for n := 0; n <= 300; n++ {
		buf := make([]byte, n)
		r.Read(buf)
		if got, want := Sum(buf), md5.Sum(buf); got != want {
			t.Fatalf("len %d: Sum = %x, crypto/md5 = %x", n, got, want)
		}
	}
}
