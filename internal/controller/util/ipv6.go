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
	"net"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const ipv6SingleStackFeatureGateFlag = "--feature-gates=IPv6SingleStack=true"

// IsIPv6SingleStack reports whether the k0s ClusterConfig describes an IPv6 single-stack network: an IPv6
// spec.network.podCIDR without dual-stack enabled.
func IsIPv6SingleStack(k0sConfig *unstructured.Unstructured) bool {
	if k0sConfig == nil {
		return false
	}

	podCIDR, _, _ := unstructured.NestedString(k0sConfig.Object, "spec", "network", "podCIDR")
	ip, _, err := net.ParseCIDR(podCIDR)
	if err != nil || ip.To4() != nil {
		return false
	}

	dualStack, _, _ := unstructured.NestedBool(k0sConfig.Object, "spec", "network", "dualStack", "enabled")
	return !dualStack
}

// WithIPv6SingleStackGate returns the k0s controller args with the IPv6SingleStack feature gate added if the
// k0s config describes an IPv6 single-stack cluster.
func WithIPv6SingleStackGate(args []string, k0sConfig *unstructured.Unstructured) []string {
	if !IsIPv6SingleStack(k0sConfig) {
		return args
	}
	for _, arg := range args {
		if arg == "--feature-gates" || strings.HasPrefix(arg, "--feature-gates=") {
			return args
		}
	}

	return append(slices.Clip(args), ipv6SingleStackFeatureGateFlag)
}
