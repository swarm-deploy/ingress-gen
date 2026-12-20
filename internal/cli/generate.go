package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/swarm-deploy/ingress-gen/internal/nginx"
	"github.com/swarm-deploy/ingress-gen/internal/source"
	"github.com/swarm-deploy/ingress-gen/pkg/httproutes"
)

func generate(options map[string]string, out io.Writer) error {
	path := ""
	var load func(string) (httproutes.Services, error)
	for _, item := range []struct {
		name string
		read func(string) (httproutes.Services, error)
	}{
		{"config", source.Standalone}, {"compose", source.Compose}, {"stacks", source.Stacks},
	} {
		if options[item.name] != "" {
			if load != nil {
				return errors.New("specify exactly one of --config, --compose or --stacks")
			}
			path, load = options[item.name], item.read
		}
	}
	if load == nil {
		return errors.New("specify exactly one of --config, --compose or --stacks")
	}
	services, err := load(path)
	if err != nil {
		return err
	}
	result, err := nginx.Generate(services, options["template"])
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if output := options["output"]; output != "" {
		if err := writeResult(output, result); err != nil {
			return fmt.Errorf("publish generated config: %w", err)
		}
		return nil
	}
	_, err = out.Write(result)
	return err
}

func writeResult(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".ingress-gen-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, writeErr := tmp.Write(data)
	if err := errors.Join(writeErr, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
