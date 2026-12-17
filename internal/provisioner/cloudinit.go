/*
Copyright 2023.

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
package provisioner

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/k0sproject/k0smotron/v2/internal/featuregate"
)

// CloudInitProvisioner implements the Provisioner interface for cloud-init.
type CloudInitProvisioner struct{}

// VarName is the name of a variable that can be used in the cloud-init template
type VarName string

const (
	// VarK0sDownloadCommands is the name of the variable that contains commands to download k0s
	VarK0sDownloadCommands VarName = "k0smotron_k0sDownloadCommands"
	// VarK0sInstallCommand is the name of the variable that contains the command to install k0s
	VarK0sInstallCommand VarName = "k0smotron_k0sInstallCommand"
	// VarK0sStartCommand is the name of the variable that contains the command to start k0s
	VarK0sStartCommand VarName = "k0smotron_k0sStartCommand"
)

// ToProvisionData converts the input data to cloud-init user data.
func (c *CloudInitProvisioner) ToProvisionData(input *InputProvisionData) ([]byte, error) {
	var b bytes.Buffer

	// Write the "header" first
	_, err := b.WriteString("## template: jinja\n")
	if err != nil {
		return nil, err
	}

	_, err = b.WriteString("#cloud-config\n")
	if err != nil {
		return nil, err
	}
	// If CloudInitVars feature is enabled write all k0smotron commands and files as jinja variables
	if len(input.Vars) > 0 && featuregate.IsEnabled(featuregate.CloudInitVars) {
		for k, v := range input.Vars {
			_, _ = b.WriteString("{% set " + string(k) + " = '" + strings.ReplaceAll(v, `"`, `\"`) + "' %}\n")
		}
		writeFilesVars(&b, input.Files)
		_, _ = b.WriteString(input.CustomUserData)
	} else {
		merged, err := mergeCustomUserData(input)
		if err != nil {
			return nil, err
		}
		var doc any = input
		if merged != nil {
			doc = merged
		}
		// Marshal the data
		enc := yaml.NewEncoder(&b)
		enc.SetIndent(2)
		// Encode already flushes the document; Close only ends the stream.
		defer func() { _ = enc.Close() }()
		err = enc.Encode(doc)
		if err != nil {
			return nil, err
		}
		if merged == nil && input.CustomUserData != "" {
			_, _ = b.WriteString("\n#cloud-config\n" + input.CustomUserData)
		}
	}

	return b.Bytes(), nil
}

var generatedKeys = regexp.MustCompile(`(?m)^(write_files|runcmd)\s*:`)

// mergeCustomUserData appends the custom write_files and runcmd to the
// generated ones, since one document holding a key twice keeps only the last.
// It returns nil for custom user data that is not a plain YAML mapping, such
// as Jinja, which is then appended verbatim.
func mergeCustomUserData(input *InputProvisionData) (*yaml.Node, error) {
	var custom yaml.Node
	if strings.Contains(input.CustomUserData, "{{") || strings.Contains(input.CustomUserData, "{%") ||
		yaml.Unmarshal([]byte(input.CustomUserData), &custom) != nil ||
		len(custom.Content) == 0 || custom.Content[0].Kind != yaml.MappingNode {
		if generatedKeys.MatchString(input.CustomUserData) {
			return nil, errors.New("custom user data that sets write_files or runcmd must be plain YAML, not Jinja: use files, preK0sCommands and postK0sCommands instead")
		}
		return nil, nil
	}

	var out yaml.Node
	if err := out.Encode(input); err != nil {
		return nil, err
	}
	generated := map[string]*yaml.Node{}
	for i := 0; i+1 < len(out.Content); i += 2 {
		generated[out.Content[i].Value] = out.Content[i+1]
	}

	m := custom.Content[0]
	for i := 0; i+1 < len(m.Content); i += 2 {
		key, value := m.Content[i], m.Content[i+1]
		list, ok := generated[key.Value]
		if !ok {
			out.Content = append(out.Content, key, value)
			continue
		}
		switch {
		case value.ShortTag() == "!!null":
		case value.Kind == yaml.SequenceNode:
			list.Content = append(list.Content, value.Content...)
			list.Style = 0 // an empty generated list is in flow style
		default:
			return nil, fmt.Errorf("custom user data: %s must be a list", key.Value)
		}
	}
	return &out, nil
}

// GetFormat returns the format 'cloud-config' of the provisioner.
func (c *CloudInitProvisioner) GetFormat() ProvisioningFormat {
	return CloudInitProvisioningFormat
}

// PermissionsAsInt converts the Permissions string to an int64.
// If Permissions is empty, it defaults to "0644".
func (f File) PermissionsAsInt() (int64, error) {
	permissions := f.Permissions
	if permissions == "" {
		permissions = "0644"
	}
	return strconv.ParseInt(permissions, 8, 32)
}

func writeFilesVars(b *bytes.Buffer, files []File) {
	if len(files) == 0 {
		return
	}
	b.WriteString("{% set k0smotron_files = [\n")
	for i, f := range files {
		// The optional keys are omitted when unset, so a file using none of
		// them renders exactly as it did before they existed.
		entries := [][2]string{
			{"path", strconv.Quote(f.Path)},
			{"content", strconv.Quote(f.Content)},
			{"permissions", strconv.Quote(f.Permissions)},
		}
		if f.Owner != "" {
			entries = append(entries, [2]string{"owner", strconv.Quote(f.Owner)})
		}
		if f.Encoding != "" {
			entries = append(entries, [2]string{"encoding", strconv.Quote(string(f.Encoding))})
		}
		if f.Append {
			entries = append(entries, [2]string{"append", strconv.FormatBool(f.Append)})
		}

		b.WriteString("  {\n")
		for j, e := range entries {
			sep := ","
			if j == len(entries)-1 {
				sep = ""
			}
			fmt.Fprintf(b, "    %q: %s%s\n", e[0], e[1], sep)
		}
		if i < len(files)-1 {
			b.WriteString("  },\n")
		} else {
			b.WriteString("  }\n")
		}
	}
	b.WriteString("] %}\n")
}
