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
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/k0sproject/version"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// DefaultK0sStableVersionURL is the k0s stable channel, the same one used by get.k0s.sh and k0sctl.
const DefaultK0sStableVersionURL = "https://docs.k0sproject.io/stable.txt"

const (
	stableVersionFetchTimeout = 3 * time.Second
	stableVersionCacheTTL     = time.Hour
	// Failures are cached too, so air-gapped setups don't wait for the timeout on every admission request.
	stableVersionFailureTTL = 10 * time.Minute
)

// K0sStableVersionResolver resolves the current k0s stable version from URL, falling back to Fallback
// when URL is empty or the version can't be fetched.
type K0sStableVersionResolver struct {
	URL      string
	Fallback string
	Client   *http.Client

	mu        sync.Mutex
	cached    string
	expiresAt time.Time
}

// Resolve returns the k0s stable version, or the fallback version if it can't be fetched.
func (r *K0sStableVersionResolver) Resolve(ctx context.Context) string {
	if r.URL == "" {
		return r.Fallback
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if time.Now().Before(r.expiresAt) {
		return r.cached
	}

	v, err := r.fetch(ctx)
	if err != nil {
		log.FromContext(ctx).Info("Failed to resolve k0s stable version, using fallback", "url", r.URL, "fallback", r.Fallback, "error", err.Error())
		r.cached, r.expiresAt = r.Fallback, time.Now().Add(stableVersionFailureTTL)
		return r.Fallback
	}

	r.cached, r.expiresAt = v, time.Now().Add(stableVersionCacheTTL)
	return v
}

func (r *K0sStableVersionResolver) fetch(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, stableVersionFetchTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.URL, nil)
	if err != nil {
		return "", err
	}

	client := r.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("unexpected status code %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64))
	if err != nil {
		return "", err
	}

	v := strings.TrimSpace(string(body))
	if !strings.Contains(v, "+k0s.") && !strings.Contains(v, "-k0s.") {
		return "", fmt.Errorf("unexpected version %q", v)
	}
	if _, err := version.NewVersion(NormalizeK0sVersion(v)); err != nil {
		return "", fmt.Errorf("invalid version %q: %w", v, err)
	}

	return v, nil
}
