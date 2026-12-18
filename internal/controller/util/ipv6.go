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
	"fmt"
	"net"
	"slices"
	"strings"

	"github.com/k0sproject/version"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const ipv6SingleStackFeatureGateFlag = "--feature-gates=IPv6SingleStack=true"

// k0s controllers reject the --feature-gates flag before this version.
var minVersionWithFeatureGates = version.MustParse("v1.34.1+k0s.0")

// IsIPv6SingleStack reports whether the k0s ClusterConfig describes an IPv6 single-stack network: an IPv6
// spec.network.podCIDR (or spec.network.serviceCIDR when podCIDR is empty) without dual-stack enabled.
func IsIPv6SingleStack(k0sConfig *unstructured.Unstructured) bool {
	if k0sConfig == nil {
		return false
	}

	podCIDR, _, _ := unstructured.NestedString(k0sConfig.Object, "spec", "network", "podCIDR")
	if podCIDR == "" {
		podCIDR, _, _ = unstructured.NestedString(k0sConfig.Object, "spec", "network", "serviceCIDR")
	}
	ip, _, err := net.ParseCIDR(podCIDR)
	if err != nil || ip.To4() != nil {
		return false
	}

	dualStack, _, _ := unstructured.NestedBool(k0sConfig.Object, "spec", "network", "dualStack", "enabled")
	return !dualStack
}

// WithIPv6SingleStackGate returns the k0s controller args with the IPv6SingleStack feature gate added if the
// k0s config describes an IPv6 single-stack cluster. It fails for k0s versions without feature gate support.
func WithIPv6SingleStackGate(args []string, k0sConfig *unstructured.Unstructured, k0sVersion string) ([]string, error) {
	if !IsIPv6SingleStack(k0sConfig) {
		return args, nil
	}
	v, err := version.NewVersion(NormalizeK0sVersion(k0sVersion))
	if err != nil {
		return nil, fmt.Errorf("invalid k0s version %q: %w", k0sVersion, err)
	}
	if v.LessThan(minVersionWithFeatureGates) {
		return nil, fmt.Errorf("IPv6 single-stack requires k0s %s or newer, got %s", minVersionWithFeatureGates, k0sVersion)
	}
	for i, arg := range args {
		gates, ok := strings.CutPrefix(arg, "--feature-gates=")
		valIdx := i
		if !ok && arg == "--feature-gates" && i+1 < len(args) {
			gates, ok, valIdx = args[i+1], true, i+1
		}
		if !ok {
			continue
		}
		// The user's explicit IPv6SingleStack setting, true or false, wins.
		if strings.Contains(gates, "IPv6SingleStack=") {
			return args, nil
		}
		out := slices.Clone(args)
		out[valIdx] += ",IPv6SingleStack=true"
		return out, nil
	}

	return append(slices.Clip(args), ipv6SingleStackFeatureGateFlag), nil
}
