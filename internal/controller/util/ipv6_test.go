//go:build !envtest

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
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func k0sNetwork(network map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"network": network}}}
}

func TestIsIPv6SingleStack(t *testing.T) {
	tests := []struct {
		name string
		cfg  *unstructured.Unstructured
		want bool
	}{
		{"nil config", nil, false},
		{"no network", &unstructured.Unstructured{Object: map[string]any{}}, false},
		{"IPv4", k0sNetwork(map[string]any{"podCIDR": "10.244.0.0/16"}), false},
		{"IPv6", k0sNetwork(map[string]any{"podCIDR": "fd00::/108", "serviceCIDR": "fd01::/108"}), true},
		{"IPv4 primary with dual-stack", k0sNetwork(map[string]any{
			"podCIDR":   "10.244.0.0/16",
			"dualStack": map[string]any{"enabled": true, "IPv6podCIDR": "fd00::/108"},
		}), false},
		{"IPv6 primary with dual-stack enabled", k0sNetwork(map[string]any{
			"podCIDR":   "fd00::/108",
			"dualStack": map[string]any{"enabled": true},
		}), false},
		{"invalid CIDR", k0sNetwork(map[string]any{"podCIDR": "nope"}), false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, IsIPv6SingleStack(tc.cfg))
		})
	}
}

func TestWithIPv6SingleStackGate(t *testing.T) {
	v6 := k0sNetwork(map[string]any{"podCIDR": "fd00::/108"})
	v4 := k0sNetwork(map[string]any{"podCIDR": "10.244.0.0/16"})

	t.Run("adds the gate for IPv6 single-stack", func(t *testing.T) {
		assert.Equal(t, []string{"--config", "/etc/k0s.yaml", "--feature-gates=IPv6SingleStack=true"},
			WithIPv6SingleStackGate([]string{"--config", "/etc/k0s.yaml"}, v6))
	})

	t.Run("leaves other stacks untouched", func(t *testing.T) {
		args := []string{"--config", "/etc/k0s.yaml"}
		assert.Equal(t, args, WithIPv6SingleStackGate(args, v4))
	})

	t.Run("respects feature gates set by the user", func(t *testing.T) {
		assert.Equal(t, []string{"--feature-gates=Other=true,IPv6SingleStack=true"},
			WithIPv6SingleStackGate([]string{"--feature-gates=Other=true"}, v6))
		assert.Equal(t, []string{"--feature-gates", "Other=true,IPv6SingleStack=true"},
			WithIPv6SingleStackGate([]string{"--feature-gates", "Other=true"}, v6))
		args := []string{"--feature-gates=IPv6SingleStack=false"}
		assert.Equal(t, args, WithIPv6SingleStackGate(args, v6))
		assert.Equal(t, []string{"--feature-gates=IPv6SingleStack=false"}, args)
	})

	t.Run("does not modify the input slice", func(t *testing.T) {
		args := make([]string, 1, 4)
		args[0] = "--a"
		_ = WithIPv6SingleStackGate(args, v6)
		assert.Equal(t, []string{"--a"}, args)
	})
}
