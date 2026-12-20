// Package cli wires command options to the generator and export job.
package cli

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/DrSmithFr/go-console/input"
	"github.com/DrSmithFr/go-console/input/option"
	"github.com/swarm-deploy/ingress-gen/internal/nginx"
	"github.com/swarm-deploy/ingress-gen/internal/shared/tracing"
)

const exportTimeout = 30 * time.Second

type flag struct {
	name        string
	fallback    string
	description string
}

var generateFlags = []flag{
	{"config", "", "Standalone services YAML"},
	{"compose", "", "Compose file"},
	{"stacks", "", "Stack index YAML"},
	{"template", "", "Custom local nginx template (default: embedded)"},
	{"output", "", "Result path (default: stdout)"},
}

var exportFlags = []flag{
	{"config", "/input/nginx.generated.conf", "Rendered nginx configuration"},
	{"certs", "/run/secrets", "Directory containing TLS PEM files"},
	{"output", "/runtime", "Runtime volume"},
	{"socket", "/control/nginx.sock", "Unix Control API socket"},
}

// Run executes one CLI invocation and finishes job tracing before returning.
func Run(ctx context.Context, args []string, out io.Writer, version, buildTime string) int {
	if len(args) == 1 && (args[0] == "--version" || args[0] == "-V" || args[0] == "version") {
		_, err := fmt.Fprintf(out, "ingress-gen %s %s\n", version, buildTime)
		return report(ctx, err)
	}
	if len(args) == 0 || (len(args) == 1 && isHelp(args[0])) ||
		(len(args) >= 1 && args[0] == "nginx" && (len(args) == 1 || (len(args) == 2 && isHelp(args[1])))) {
		_, err := fmt.Fprintln(out, "Usage: ingress-gen nginx <generate|export> [options]\n       ingress-gen --version")
		return report(ctx, err)
	}
	if len(args) < 2 || args[0] != "nginx" {
		return report(ctx, fmt.Errorf("expected nginx generate or nginx export"))
	}
	switch args[1] {
	case "generate":
		return runCommand(ctx, out, args[1:], generateFlags, func(values map[string]string) error {
			return generate(values, out)
		})
	case "export":
		return runCommand(ctx, out, args[1:], exportFlags, func(values map[string]string) error {
			return export(ctx, values, version, buildTime)
		})
	default:
		return report(ctx, fmt.Errorf("expected nginx generate or nginx export"))
	}
}

func runCommand(ctx context.Context, out io.Writer, args []string, flags []flag, run func(map[string]string) error) int {
	if len(args) == 2 && isHelp(args[1]) {
		return report(ctx, help(out, args[0], flags))
	}
	values, err := parse(args, flags)
	if err != nil {
		return report(ctx, err)
	}
	return report(ctx, run(values))
}

func isHelp(arg string) bool { return arg == "-h" || arg == "--help" || arg == "help" }

func help(out io.Writer, command string, flags []flag) error {
	var text strings.Builder
	fmt.Fprintf(&text, "Usage: ingress-gen nginx %s [options]\n", command)
	if command == "generate" {
		text.WriteString("Specify exactly one of --config, --compose or --stacks.\n")
	}
	for _, spec := range flags {
		fmt.Fprintf(&text, "  --%-10s %s", spec.name, spec.description)
		if spec.fallback != "" {
			fmt.Fprintf(&text, " (default: %s)", spec.fallback)
		}
		text.WriteByte('\n')
	}
	_, err := io.WriteString(out, text.String())
	return err
}

func parse(args []string, flags []flag) (values map[string]string, err error) {
	// go-console's Script calls os.Exit. Its input parser can be used without
	// taking ownership of process exit or diagnostic streams.
	defer func() {
		if failure := recover(); failure != nil {
			if parseErr, ok := failure.(error); ok {
				err = fmt.Errorf("parse %s options: %w", args[0], parseErr)
				return
			}
			panic(failure)
		}
	}()
	parser := input.NewArgvInput(args)
	for _, spec := range flags {
		opt := option.New(spec.name, option.Required)
		if spec.fallback != "" {
			opt.SetDefault(spec.fallback)
		}
		parser.Definition().AddOption(*opt)
	}
	parser.Parse()
	values = make(map[string]string, len(flags))
	for _, spec := range flags {
		values[spec.name] = parser.Option(spec.name)
	}
	return values, nil
}

func export(ctx context.Context, options map[string]string, version, buildTime string) error {
	tracer, cleanup := tracing.Start(ctx, version, buildTime)
	ctx, span := tracer.Start(ctx, "ingress.export")
	ctx, cancel := context.WithTimeout(ctx, exportTimeout)
	defer cancel()
	control := nginx.NewControl(options["socket"], tracer)
	exporter := nginx.NewExporter(control, tracer)
	err := exporter.Export(ctx, options["config"], options["certs"], options["output"])
	tracing.FailSpan(span, err)
	span.End()
	if err != nil {
		fields := append(tracing.LogFields(ctx), "error", err)
		slog.ErrorContext(ctx, "nginx export failed", fields...)
	}
	cleanup(ctx)
	// The error has already been logged with the job's trace context.
	if err != nil {
		return loggedError{}
	}
	return nil
}

type loggedError struct{}

func (loggedError) Error() string { return "nginx export failed" }

func report(ctx context.Context, err error) int {
	if err == nil {
		return 0
	}
	if _, logged := err.(loggedError); !logged {
		slog.ErrorContext(ctx, "ingress-gen command failed", "error", err)
	}
	return 1
}
