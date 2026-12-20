package nginx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/swarm-deploy/ingress-gen/internal/shared/tracing"
	"go.opentelemetry.io/otel/attribute"
	semconv "go.opentelemetry.io/otel/semconv/v1.42.0"
	"go.opentelemetry.io/otel/trace"
)

const (
	readinessPath  = "/1/nginx"
	reloadPath     = "/1/control/config"
	maxControlBody = 64 << 10
	requestTimeout = 4 * time.Second
	waitInterval   = 150 * time.Millisecond
)

// Control is an HTTP client for the local nginx Unix socket.
type Control struct {
	client *http.Client
	tracer trace.Tracer
}

// NewControl creates a Control API client.
func NewControl(socket string, tracer trace.Tracer) *Control {
	dialer := net.Dialer{Timeout: requestTimeout}
	return &Control{tracer: tracer, client: &http.Client{
		Timeout: requestTimeout,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, "unix", socket)
			},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (c *Control) wait(ctx context.Context) (err error) {
	ctx, span := c.tracer.Start(ctx, "nginx.control.wait")
	start := time.Now()
	attempt := 0
	defer func() {
		span.SetAttributes(tracing.Attempts.Int(attempt), tracing.WaitMilliseconds.Int64(time.Since(start).Milliseconds()))
		tracing.FailSpan(span, err)
		span.End()
	}()
	var lastFailure error
	for ctx.Err() == nil {
		attempt++
		status, _, failure := c.request(ctx, http.MethodGet, readinessPath)
		if failure == nil && status == http.StatusOK {
			return nil
		}
		if failure == nil {
			return fmt.Errorf("GET %s returned HTTP %d", readinessPath, status)
		}
		if ctx.Err() == nil || lastFailure == nil {
			lastFailure = failure
		}
		span.AddEvent("retry", trace.WithAttributes(tracing.Attempt.Int(attempt), tracing.Reason.String(failure.Error())))
		select {
		case <-ctx.Done():
		case <-time.After(waitInterval):
		}
	}
	return fmt.Errorf("wait for nginx Control API: %w", errors.Join(ctx.Err(), lastFailure))
}

func (c *Control) reload(ctx context.Context, attempt int) (status int, err error) {
	ctx, span := c.tracer.Start(ctx, "nginx.control.reload", trace.WithAttributes(
		semconv.HTTPRequestMethodKey.String(http.MethodPatch),
		semconv.URLPath(reloadPath),
		tracing.Attempt.Int(attempt),
	))
	defer func() {
		if status != 0 {
			span.SetAttributes(semconv.HTTPResponseStatusCode(status))
		}
		tracing.FailSpan(span, err)
		span.End()
	}()
	status, body, err := c.request(ctx, http.MethodPatch, reloadPath)
	if status == http.StatusOK {
		return status, nil
	}
	if status == http.StatusUnprocessableEntity {
		return status, fmt.Errorf("PATCH %s returned HTTP 422: %s", reloadPath, safeRejection(body))
	}
	if err != nil {
		return status, err
	}
	return status, fmt.Errorf("PATCH %s returned HTTP %d", reloadPath, status)
}

func (c *Control) request(ctx context.Context, method, path string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://nginx"+path, nil)
	if err != nil {
		return 0, nil, fmt.Errorf("construct nginx Control API request")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%s %s: %s", method, path, connectionReason(err))
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxControlBody+1))
	if err != nil || len(body) > maxControlBody {
		return resp.StatusCode, nil, fmt.Errorf("%s %s: HTTP %d response body could not be read within limits", method, path, resp.StatusCode)
	}
	return resp.StatusCode, body, nil
}

func connectionReason(err error) string {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "Unix socket is missing"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "Unix socket refused the connection"
	case errors.Is(err, os.ErrPermission):
		return "Unix socket permission denied"
	case errors.Is(err, context.DeadlineExceeded):
		return "request deadline exceeded"
	case errors.Is(err, context.Canceled):
		return "request canceled"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "connection closed before the response"
	default:
		return "Control API transport failure"
	}
}

func safeRejection(body []byte) string {
	// Classify nginx's logs without emitting arbitrary text from a rejected config.
	var response struct{ Logs json.RawMessage }
	if json.Unmarshal(body, &response) == nil {
		logs := strings.ToLower(string(response.Logs))
		for _, reason := range []struct{ match, message string }{
			{"unknown directive", "unknown nginx directive"},
			{"invalid number of arguments", "invalid nginx directive argument count"},
			{"duplicate", "duplicate nginx configuration entry"},
			{"unexpected", "unexpected nginx syntax"},
			{"cannot load certificate", "nginx could not load a certificate"},
			{"bind()", "nginx could not bind a listener"},
		} {
			if strings.Contains(logs, reason.match) {
				return reason.message
			}
		}
	}
	return "nginx rejected the configuration (see nginx error log)"
}

func revisionAttributes(previous, next string) trace.SpanStartOption {
	return trace.WithAttributes([]attribute.KeyValue{
		tracing.PreviousRevision.String(previous),
		tracing.Revision.String(next),
	}...)
}
