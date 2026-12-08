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
)

func TestHostPortURL(t *testing.T) {
	assert.Equal(t, "https://10.0.0.1:6443", HostPortURL("https", "10.0.0.1", 6443))
	assert.Equal(t, "https://api.example.com:443", HostPortURL("https", "api.example.com", int64(443)))
	assert.Equal(t, "https://[fd00::1]:6443", HostPortURL("https", "fd00::1", 6443))
	assert.Equal(t, "https://[fd00::1]:9443", HostPortURL("https", "fd00::1", "9443"))
	assert.Equal(t, "https://[fd00::1]:443", HostPortURL("https", "fd00::1", int32(443)))
	assert.Equal(t, "http://10.0.0.1:8132", HostPortURL("http", "10.0.0.1", 8132))
	assert.Equal(t, "http://[fd00::1]:8132", HostPortURL("http", "fd00::1", 8132))
}
