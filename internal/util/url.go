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
)

// HostPortURL returns the URL "scheme://host:port". IPv6 hosts are enclosed in square brackets,
// which is what hand-built "%s:%d" URLs miss. The host must not be bracketed already.
func HostPortURL[P ~int | ~int32 | ~int64 | ~string](scheme, host string, port P) string {
	return scheme + "://" + net.JoinHostPort(host, fmt.Sprint(port))
}
