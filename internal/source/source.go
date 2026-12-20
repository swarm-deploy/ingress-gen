// Package source reads the supported route input documents.
package source

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/swarm-deploy/ingress-gen/pkg/httproutes"
	"go.yaml.in/yaml/v3"
)

// Standalone loads a services.yaml file.
func Standalone(path string) (httproutes.Services, error) {
	var file struct {
		Services httproutes.Services `yaml:"services"`
	}
	if err := decode(path, &file, true); err != nil {
		return nil, err
	}
	if file.Services == nil {
		return nil, fmt.Errorf("%s: expected services mapping", path)
	}
	return file.Services, nil
}

// Compose loads routing labels from services in a Compose file.
func Compose(path string) (httproutes.Services, error) {
	return readCompose(path, "")
}

// Stacks loads routing labels from the referenced stack Compose files.
func Stacks(path string) (httproutes.Services, error) {
	var file struct {
		Stacks []struct {
			Name        string `yaml:"name"`
			ComposeFile string `yaml:"composeFile"`
		} `yaml:"stacks"`
	}
	if err := decode(path, &file, false); err != nil {
		return nil, err
	}
	if file.Stacks == nil {
		return nil, fmt.Errorf("%s: expected stacks sequence", path)
	}
	services := make(httproutes.Services)
	names := make(map[string]bool)
	for _, stack := range file.Stacks {
		if stack.Name == "" || stack.ComposeFile == "" || filepath.IsAbs(stack.ComposeFile) ||
			strings.ContainsAny(stack.Name+stack.ComposeFile, "$\r\n\x00") {
			return nil, fmt.Errorf("%s: stack requires a literal name and relative composeFile", path)
		}
		if names[stack.Name] {
			return nil, fmt.Errorf("%s: duplicate stack %q", path, stack.Name)
		}
		names[stack.Name] = true
		composePath := filepath.Join(filepath.Dir(path), stack.ComposeFile)
		found, err := readCompose(composePath, stack.Name+"_")
		if err != nil {
			return nil, fmt.Errorf("%s: stack %q: %w", path, stack.Name, err)
		}
		for name, service := range found {
			if _, exists := services[name]; exists {
				return nil, fmt.Errorf("%s: %s: duplicate upstream %q", path, composePath, name)
			}
			services[name] = service
		}
	}
	return services, nil
}

func readCompose(path, prefix string) (httproutes.Services, error) {
	var file struct {
		Services map[string]struct {
			Deploy struct {
				Labels deployLabels `yaml:"labels"`
			} `yaml:"deploy"`
		} `yaml:"services"`
	}
	if err := decode(path, &file, false); err != nil {
		return nil, err
	}
	if file.Services == nil {
		return nil, fmt.Errorf("%s: expected services mapping", path)
	}
	services := make(httproutes.Services)
	for name, data := range file.Services {
		service, err := httproutes.ParseLabels(data.Deploy.Labels)
		if err != nil {
			return nil, fmt.Errorf("%s: service %q: %w", path, name, err)
		}
		if len(service.Routes) != 0 {
			services[prefix+name] = service
		}
	}
	return services, nil
}

type deployLabels map[string]string

func (labels *deployLabels) UnmarshalYAML(node *yaml.Node) error {
	found := make(deployLabels)
	switch node.Kind {
	case yaml.MappingNode:
		for i := 0; i < len(node.Content); i += 2 {
			key, value := node.Content[i], node.Content[i+1]
			if key.ShortTag() == "!!merge" {
				return fmt.Errorf("line %d: YAML merges in deploy labels are unsupported", key.Line)
			}
			if key.Kind != yaml.ScalarNode || key.Tag != "!!str" {
				return fmt.Errorf("line %d: deploy label name must be a string", key.Line)
			}
			if !supportedLabel(key.Value) {
				continue
			}
			if value.Kind != yaml.ScalarNode || value.ShortTag() == "!!null" {
				return fmt.Errorf("line %d: label %q requires a literal value", value.Line, key.Value)
			}
			if err := found.put(key.Value, value.Value, value.Line); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		for _, item := range node.Content {
			if item.Kind != yaml.ScalarNode || item.Tag != "!!str" {
				return fmt.Errorf("line %d: deploy label must be a string", item.Line)
			}
			key, value, ok := strings.Cut(item.Value, "=")
			if !supportedLabel(key) {
				continue
			}
			if !ok {
				return fmt.Errorf("line %d: label %q requires a value", item.Line, key)
			}
			if err := found.put(key, value, item.Line); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("line %d: expected deploy labels mapping or sequence", node.Line)
	}
	*labels = found
	return nil
}

func supportedLabel(key string) bool {
	return key == "http.port" || strings.HasPrefix(key, "http.routes.")
}

func (labels deployLabels) put(key, value string, line int) error {
	if _, exists := labels[key]; exists {
		return fmt.Errorf("line %d: duplicate deploy label %q", line, key)
	}
	if strings.Contains(value, "$") {
		return fmt.Errorf("line %d: label %q: variables are unsupported", line, key)
	}
	labels[key] = value
	return nil
}

func decode(path string, out any, strict bool) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read input: %w", err)
	}
	input := yaml.NewDecoder(bytes.NewReader(data))
	var node yaml.Node
	if err := input.Decode(&node); err != nil {
		return fmt.Errorf("%s: decode YAML: %w", path, err)
	}
	if err := checkMappingKeys(&node); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if err := input.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%s: expected exactly one YAML document", path)
	}
	input = yaml.NewDecoder(bytes.NewReader(data))
	input.KnownFields(strict)
	if err := input.Decode(out); err != nil {
		return fmt.Errorf("%s: decode input: %w", path, err)
	}
	return nil
}

func checkMappingKeys(node *yaml.Node) error {
	if node.Kind == yaml.MappingNode {
		seen := make(map[string]bool)
		for i := 0; i < len(node.Content); i += 2 {
			key := node.Content[i]
			if key.Kind != yaml.ScalarNode {
				return fmt.Errorf("line %d: expected a scalar mapping key", key.Line)
			}
			if seen[key.Value] {
				return fmt.Errorf("line %d: duplicate mapping key %q", key.Line, key.Value)
			}
			seen[key.Value] = true
		}
	}
	for _, child := range node.Content {
		if err := checkMappingKeys(child); err != nil {
			return err
		}
	}
	return nil
}
