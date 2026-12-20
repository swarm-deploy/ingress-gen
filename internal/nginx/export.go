package nginx

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/swarm-deploy/ingress-gen/internal/shared/tracing"
	"github.com/swarm-deploy/ingress-gen/pkg/httproutes"
	"go.opentelemetry.io/otel/trace"
)

// Exporter publishes complete revisions and coordinates reload and recovery.
type Exporter struct {
	control *Control
	tracer  trace.Tracer
}

// NewExporter wires a revision publisher to a local nginx control client.
func NewExporter(control *Control, tracer trace.Tracer) *Exporter {
	return &Exporter{control: control, tracer: tracer}
}

// Export publishes one requested configuration and PEM set.
func (e *Exporter) Export(ctx context.Context, config, certs, output string) error {
	files, err := e.read(ctx, config, certs)
	if err != nil {
		return err
	}
	v, err := openVolume(output)
	if err != nil {
		return err
	}
	unlock, err := v.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	previous, active, err := v.links()
	if err != nil {
		return err
	}
	// An interrupted export may have left nginx unable to start its Control API.
	if active != previous {
		if err := e.rollback(ctx, v, previous, active, true); err != nil {
			return err
		}
	}
	e.prune(ctx, v, previous)
	if err := e.control.wait(ctx); err != nil {
		return err
	}
	next, err := e.stage(ctx, v, files)
	if err != nil {
		return err
	}
	if err := e.activate(ctx, v, previous, next); err != nil {
		e.prune(ctx, v, previous)
		return err
	}
	for attempt := 1; attempt <= 2; attempt++ {
		status, reloadErr := e.control.reload(ctx, attempt)
		switch status {
		case http.StatusOK:
			if err := v.confirm(next); err != nil {
				return fmt.Errorf("nginx accepted revision %s but recording confirmation failed: %w", next, err)
			}
			e.prune(ctx, v, next)
			return nil
		case http.StatusUnprocessableEntity:
			// A prior lost response could already have applied this revision.
			if attempt == 1 {
				return errors.Join(reloadErr, e.rollback(ctx, v, previous, next, false))
			}
			return errors.Join(fmt.Errorf("reload outcome remains uncertain after retry: %w", reloadErr),
				e.rollback(ctx, v, previous, next, true))
		default:
			fields := append(tracing.LogFields(ctx), "attempt", attempt, "error", reloadErr)
			slog.ErrorContext(ctx, "nginx reload outcome uncertain", fields...)
			if attempt == 2 || ctx.Err() != nil {
				return errors.Join(fmt.Errorf("could not confirm nginx reload: %w", reloadErr),
					e.rollback(ctx, v, previous, next, true))
			}
		}
	}
	panic("unreachable reload attempt")
}

func (e *Exporter) read(ctx context.Context, config, certs string) (files map[string][]byte, err error) {
	ctx, span := e.tracer.Start(ctx, "ingress.input.read")
	stage := "config"
	defer func() {
		if err != nil {
			span.SetAttributes(tracing.Stage.String(stage))
		}
		tracing.FailSpan(span, err)
		span.End()
	}()
	data, err := os.ReadFile(config)
	if err != nil {
		return nil, fmt.Errorf("read nginx config: %w", err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, errors.New("read nginx config: empty input")
	}
	span.SetAttributes(tracing.ConfigBytes.Int(len(data)))
	stage = "certs"
	entries, err := os.ReadDir(certs)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read TLS directory: %w", err)
	}
	// A Docker Swarm job with HTTP-only routes may have no secret mount.
	files = map[string][]byte{configName: data}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		alias, ok := strings.CutSuffix(entry.Name(), ".pem")
		if !ok {
			continue
		}
		if !httproutes.ValidCertName(alias) || !entry.Type().IsRegular() {
			return nil, errors.New("TLS directory contains a PEM with an invalid alias or file type")
		}
		pem, err := e.readCertificate(ctx, certs, alias)
		if err != nil {
			return nil, err
		}
		files[entry.Name()] = pem
	}
	span.SetAttributes(tracing.CertCount.Int(len(files) - 1))
	return files, nil
}

func (e *Exporter) readCertificate(ctx context.Context, certs, alias string) (pem []byte, err error) {
	_, span := e.tracer.Start(ctx, "ingress.certificate.validate",
		trace.WithAttributes(tracing.CertAlias.String(alias)))
	defer func() {
		span.SetAttributes(tracing.CertValid.Bool(err == nil))
		tracing.FailSpan(span, err)
		span.End()
	}()
	pem, err = os.ReadFile(filepath.Join(certs, alias+".pem"))
	if err != nil {
		return nil, fmt.Errorf("read TLS PEM %q: %w", alias, err)
	}
	pair, err := tls.X509KeyPair(pem, pem)
	if err != nil {
		if strings.Contains(err.Error(), "does not match") {
			return nil, fmt.Errorf("validate TLS PEM %q: private key does not match certificate", alias)
		}
		return nil, fmt.Errorf("validate TLS PEM %q: invalid certificate or private key", alias)
	}
	if pair.Leaf != nil {
		span.SetAttributes(tracing.CertNotAfter.String(pair.Leaf.NotAfter.UTC().Format("2006-01-02T15:04:05Z")))
	}
	return pem, nil
}

func (e *Exporter) stage(ctx context.Context, v volume, files map[string][]byte) (string, error) {
	_, span := e.tracer.Start(ctx, "ingress.revision.stage",
		trace.WithAttributes(tracing.FileCount.Int(len(files))))
	defer span.End()
	name, err := v.stage(files)
	span.SetAttributes(tracing.Revision.String(name))
	tracing.FailSpan(span, err)
	return name, err
}

func (e *Exporter) activate(ctx context.Context, v volume, previous, next string) error {
	_, span := e.tracer.Start(ctx, "ingress.revision.activate", revisionAttributes(previous, next))
	defer span.End()
	err := v.activate(next)
	if err != nil {
		err = fmt.Errorf("activate revision %s: %w", next, err)
		tracing.FailSpan(span, err)
	}
	return err
}

func (e *Exporter) rollback(ctx context.Context, v volume, previous, next string, uncertain bool) error {
	ctx, span := e.tracer.Start(ctx, "ingress.revision.rollback", revisionAttributes(next, previous))
	defer span.End()
	reason := "reload rejected"
	if uncertain {
		reason = "reload unconfirmed"
	}
	err := v.activate(previous)
	span.SetAttributes(tracing.Reason.String(reason), tracing.Restored.Bool(err == nil))
	if err != nil {
		err = fmt.Errorf("restore confirmed revision: %w", err)
		tracing.FailSpan(span, err)
		return err
	}
	if !uncertain {
		e.prune(ctx, v, previous)
	}
	return nil
}

func (e *Exporter) prune(ctx context.Context, v volume, keep ...string) {
	if err := v.prune(keep...); err != nil {
		fields := append(tracing.LogFields(ctx), "error", err)
		slog.ErrorContext(ctx, "prune old nginx revisions failed", fields...)
	}
}
