package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/swarm-deploy/ingress-gen/internal/testcert"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

func TestShortLivedExportDeliversTrace(t *testing.T) {
	root := t.TempDir()
	binary := filepath.Join(root, "ingress-gen")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, ".")
	output, err := build.CombinedOutput()
	require.NoError(t, err, "%s", output)
	config := filepath.Join(root, "input.conf")
	const configMarker = "CONFIG_MARKER_DO_NOT_EXPORT"
	const authMarker = "AUTH_MARKER_DO_NOT_EXPORT"
	require.NoError(t, os.WriteFile(config, []byte(configMarker), 0600))
	pem := testcert.NewCA(t).Issue(t, 7, "example.org")
	require.NoError(t, os.WriteFile(filepath.Join(root, "default.pem"), pem, 0600))

	dir, err := os.MkdirTemp("", "ig-runner-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "control")
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)
	var reload atomic.Int32
	reload.Store(http.StatusOK)
	control := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(200)
			return
		}
		status := reload.Load()
		w.WriteHeader(int(status))
		if status == http.StatusUnprocessableEntity {
			_, _ = fmt.Fprintf(w, `{"logs":[{"message":"unknown directive %s"}]}`, configMarker)
		}
	})}
	t.Cleanup(func() { _ = control.Close() })
	go func() { _ = control.Serve(listener) }()

	payloads := make(chan []byte, 8)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil || r.URL.Path != "/v1/traces" || r.Header.Get("Authorization") != authMarker {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		payloads <- body
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(receiver.Close)

	t.Run("success", func(t *testing.T) {
		runExport(t, binary, root, socket, receiver.URL, false, false, pem, configMarker, authMarker)
		spans := readTrace(t, payloads, pem, configMarker, authMarker)
		require.Contains(t, spans, "ingress.certificate.validate")
		require.Equal(t, tracepb.Status_STATUS_CODE_UNSET, spans["ingress.export"].Status.GetCode())
	})
	t.Run("rejected and rolled back", func(t *testing.T) {
		reload.Store(http.StatusUnprocessableEntity)
		runExport(t, binary, root, socket, receiver.URL, false, true, pem, configMarker, authMarker)
		spans := readTrace(t, payloads, pem, configMarker, authMarker)
		require.Equal(t, tracepb.Status_STATUS_CODE_ERROR, spans["ingress.export"].Status.GetCode())
		require.Equal(t, tracepb.Status_STATUS_CODE_ERROR, spans["nginx.control.reload"].Status.GetCode())
		require.Equal(t, tracepb.Status_STATUS_CODE_UNSET, spans["ingress.revision.rollback"].Status.GetCode())
	})
	t.Run("disabled", func(t *testing.T) {
		runExport(t, binary, root, socket, receiver.URL, true, true, pem, configMarker, authMarker)
		select {
		case <-payloads:
			t.Fatal("disabled SDK exported a trace")
		default:
		}
	})
	t.Run("collector unavailable", func(t *testing.T) {
		dead := httptest.NewServer(http.NotFoundHandler())
		endpoint := dead.URL
		dead.Close()
		reload.Store(http.StatusOK)
		runExport(t, binary, root, socket, endpoint, false, false, pem, configMarker, authMarker)
	})
}

func runExport(t *testing.T, binary, root, socket, endpoint string, disabled, fail bool, pem []byte, markers ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "nginx", "export",
		"--config", filepath.Join(root, "input.conf"), "--certs", root, "--output", root, "--socket", socket)
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "OTEL_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "OTEL_EXPORTER_OTLP_ENDPOINT="+endpoint,
		"OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf",
		"OTEL_EXPORTER_OTLP_HEADERS=Authorization="+markers[1],
		"OTEL_SERVICE_NAME=ingress-gen-subprocess-test",
		fmt.Sprintf("OTEL_SDK_DISABLED=%t", disabled))
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	require.NoError(t, ctx.Err())
	if fail {
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit)
		require.Equal(t, 1, exit.ExitCode())
		if !disabled {
			require.Contains(t, stderr.String(), "trace_id")
			require.Contains(t, stderr.String(), "span_id")
		}
	} else {
		require.NoError(t, err)
	}
	require.Empty(t, stdout.String())
	checkPrivate(t, stderr.Bytes(), pem, markers...)
}

func readTrace(t *testing.T, payloads <-chan []byte, pem []byte, markers ...string) map[string]*tracepb.Span {
	t.Helper()
	select {
	case body := <-payloads:
		checkPrivate(t, body, pem, markers...)
		var request collector.ExportTraceServiceRequest
		require.NoError(t, proto.Unmarshal(body, &request))
		require.Len(t, request.ResourceSpans, 1)
		require.Contains(t, fmt.Sprint(request.ResourceSpans[0].Resource.Attributes), "ingress-gen-subprocess-test")
		spans := make(map[string]*tracepb.Span)
		for _, scope := range request.ResourceSpans[0].ScopeSpans {
			for _, span := range scope.Spans {
				spans[span.Name] = span
				require.GreaterOrEqual(t, span.EndTimeUnixNano, span.StartTimeUnixNano)
			}
		}
		require.Contains(t, spans, "ingress.export")
		require.Equal(t, spans["ingress.export"].SpanId, spans["nginx.control.reload"].ParentSpanId)
		return spans
	default:
		t.Fatal("receiver had no complete trace at subprocess exit")
		return nil
	}
}

func checkPrivate(t *testing.T, payload, pem []byte, markers ...string) {
	t.Helper()
	require.False(t, bytes.Contains(payload, pem))
	for _, marker := range append(markers, "BEGIN PRIVATE KEY", "BEGIN CERTIFICATE") {
		require.False(t, bytes.Contains(payload, []byte(marker)), "sensitive marker escaped")
	}
}
