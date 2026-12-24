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

package util

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

const fallbackVersion = "v1.37.3-k0s.0"

func TestK0sStableVersionResolver(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"stable version", http.StatusOK, "v1.38.1+k0s.0\n", "v1.38.1+k0s.0"},
		{"server error", http.StatusInternalServerError, "", fallbackVersion},
		{"not a k0s version", http.StatusOK, "<html>oops</html>", fallbackVersion},
		{"invalid version", http.StatusOK, "vfoo+k0s.0", fallbackVersion},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			r := &K0sStableVersionResolver{URL: srv.URL, Fallback: fallbackVersion}
			assert.Equal(t, tt.want, r.Resolve(context.Background()))
		})
	}
}

func TestK0sStableVersionResolver_EmptyURLUsesFallback(t *testing.T) {
	r := &K0sStableVersionResolver{Fallback: fallbackVersion}
	assert.Equal(t, fallbackVersion, r.Resolve(context.Background()))
}

func TestK0sStableVersionResolver_CachesResult(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		_, _ = w.Write([]byte("v1.38.1+k0s.0"))
	}))
	defer srv.Close()

	r := &K0sStableVersionResolver{URL: srv.URL, Fallback: fallbackVersion}
	r.Resolve(context.Background())
	r.Resolve(context.Background())
	assert.Equal(t, 1, requests)
}
