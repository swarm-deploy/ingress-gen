package nginx

import (
	"context"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/swarm-deploy/ingress-gen/internal/testcert"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestExportRecovery(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		responses []int
		expected  string
		active    string
	}{
		{"accepted", []int{200}, "", "candidate"},
		{"rejected", []int{422}, "unknown nginx directive", "initial"},
		{"lost then accepted", []int{0, 200}, "", "candidate"},
		{"lost both times", []int{0, 0}, "could not confirm", "initial"},
		{"lost then rejected", []int{0, 422}, "remains uncertain", "initial"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			config := filepath.Join(dir, "input.conf")
			root := filepath.Join(dir, "runtime")
			certs := filepath.Join(dir, "certs")
			require.NoError(t, os.Mkdir(root, 0700))
			require.NoError(t, os.Mkdir(certs, 0700))
			require.NoError(t, os.WriteFile(filepath.Join(certs, "default.pem"), testcert.NewCA(t).Issue(t, 2, "example.org"), 0600))
			require.NoError(t, os.WriteFile(filepath.Join(certs, "otel-credentials"), []byte("ignore-credential"), 0600))
			require.NoError(t, os.WriteFile(config, []byte("initial"), 0600))

			var calls atomic.Int32
			socket := serveUnix(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == readinessPath {
					w.WriteHeader(200)
					return
				}
				assert.Equal(t, http.MethodPatch, r.Method)
				assert.Equal(t, reloadPath, r.URL.Path)
				assert.Zero(t, r.ContentLength)
				index := int(calls.Add(1)) - 1
				status := 200
				if index != 0 && index <= len(tc.responses) {
					status = tc.responses[index-1]
				}
				if status == 0 {
					conn, _, err := w.(http.Hijacker).Hijack()
					if assert.NoError(t, err) {
						_ = conn.Close()
					}
					return
				}
				w.WriteHeader(status)
				if status == 422 {
					_, _ = fmt.Fprint(w, `{"logs":[{"message":"unknown directive RAW_SECRET_SENTINEL"}]}`)
				}
			}))

			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			tracer := provider.Tracer("test")
			exp := NewExporter(NewControl(socket, tracer), tracer)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			require.NoError(t, exp.Export(ctx, config, certs, root))
			require.NoError(t, os.WriteFile(config, []byte("candidate"), 0600))
			ctx, parent := tracer.Start(ctx, "ingress.export")
			err := exp.Export(ctx, config, certs, root)
			parent.End()
			if tc.expected == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.expected)
				assert.NotContains(t, err.Error(), "RAW_SECRET_SENTINEL")
			}
			data, err := os.ReadFile(filepath.Join(root, "current", configName))
			require.NoError(t, err)
			assert.Equal(t, tc.active, string(data))
			entries, err := os.ReadDir(filepath.Join(root, "current"))
			require.NoError(t, err)
			require.Len(t, entries, 2)
			info, err := os.Stat(filepath.Join(root, "current", "default.pem"))
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0600), info.Mode().Perm())
			assert.Equal(t, int32(1+len(tc.responses)), calls.Load())
			for _, span := range recorder.Ended() {
				assert.NotContains(t, fmt.Sprint(span.Events()), "RAW_SECRET_SENTINEL")
				if span.Name() == "ingress.input.read" && span.Parent().IsValid() {
					assert.Equal(t, parent.SpanContext().SpanID(), span.Parent().SpanID())
				}
			}
			require.NoError(t, exp.Export(ctx, config, certs, root))
			data, err = os.ReadFile(filepath.Join(root, "current", configName))
			require.NoError(t, err)
			assert.Equal(t, "candidate", string(data))
		})
	}
}

func TestInterruptedPublicationBeforeControlReady(t *testing.T) {
	t.Parallel()
	for _, confirmed := range []bool{false, true} {
		t.Run(fmt.Sprintf("confirmed=%t", confirmed), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			v, err := openVolume(root)
			require.NoError(t, err)
			var previous string
			if confirmed {
				previous, err = v.stage(map[string][]byte{configName: []byte("server { listen 80; }")})
				require.NoError(t, err)
				require.NoError(t, v.confirm(previous))
			}
			bad, err := v.stage(map[string][]byte{configName: []byte("bad_directive;")})
			require.NoError(t, err)
			require.NoError(t, v.activate(bad))
			input := filepath.Join(root, "requested.conf")
			require.NoError(t, os.WriteFile(input, []byte("server { listen 81; }"), 0600))

			// nginx cannot open its socket while the invalid revision is active.
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			tracer := sdktrace.NewTracerProvider().Tracer("test")
			exp := NewExporter(NewControl(filepath.Join(root, "missing.sock"), tracer), tracer)
			require.ErrorIs(t, exp.Export(ctx, input, root, root), context.DeadlineExceeded)
			saved, active, err := v.links()
			require.NoError(t, err)
			require.Equal(t, previous, saved)
			require.Equal(t, previous, active)
		})
	}
}

func TestInterruptedPublicationConverges(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	v, err := openVolume(root)
	require.NoError(t, err)
	initial, err := v.stage(map[string][]byte{configName: []byte("initial")})
	require.NoError(t, err)
	require.NoError(t, v.activate(initial))
	require.NoError(t, v.confirm(initial))
	interrupted, err := v.stage(map[string][]byte{configName: []byte("interrupted")})
	require.NoError(t, err)
	require.NoError(t, v.activate(interrupted))
	input := filepath.Join(root, "requested.conf")
	require.NoError(t, os.WriteFile(input, []byte("requested"), 0600))
	socket := serveUnix(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(200)
	}))
	tracer := sdktrace.NewTracerProvider().Tracer("test")
	require.NoError(t, NewExporter(NewControl(socket, tracer), tracer).Export(t.Context(), input, root, root))
	active, err := os.ReadFile(filepath.Join(root, "current", configName))
	require.NoError(t, err)
	assert.Equal(t, "requested", string(active))
	require.NoDirExists(t, filepath.Join(v.state, interrupted))
	require.NoDirExists(t, filepath.Join(v.state, initial))
}

func TestBadPEMRejectedBeforePublication(t *testing.T) {
	t.Parallel()
	ca := testcert.NewCA(t)
	leaf, _ := pem.Decode(ca.Issue(t, 2, "example.org"))
	_, wrongKey := pem.Decode(ca.Issue(t, 3, "example.org"))
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"invalid PEM", []byte("PEM_PRIVATE_SENTINEL")},
		{"mismatched key", append(pem.EncodeToMemory(leaf), wrongKey...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			config := filepath.Join(dir, "source.conf")
			require.NoError(t, os.WriteFile(config, []byte("config"), 0600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "default.pem"), tc.data, 0600))
			tracer := sdktrace.NewTracerProvider().Tracer("test")
			err := NewExporter(NewControl(filepath.Join(dir, "missing.sock"), tracer), tracer).Export(t.Context(), config, dir, dir)
			require.ErrorContains(t, err, "validate TLS PEM")
			require.NotContains(t, err.Error(), "PEM_PRIVATE_SENTINEL")
			require.NoDirExists(t, filepath.Join(dir, stateDirectory))
		})
	}
}

func TestControlWaitTimeout(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	tracer := sdktrace.NewTracerProvider().Tracer("test")
	err := NewControl(filepath.Join(t.TempDir(), "missing.sock"), tracer).wait(ctx)
	require.ErrorContains(t, err, "Unix socket is missing")
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func serveUnix(t *testing.T, handler http.Handler) string {
	t.Helper()
	// Keep the socket path within the Linux sockaddr_un limit.
	dir, err := os.MkdirTemp("", "ig-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "control")
	listener, err := net.Listen("unix", path)
	require.NoError(t, err)
	server := &http.Server{Handler: handler, ReadHeaderTimeout: time.Second}
	t.Cleanup(func() { _ = server.Close() })
	go func() { _ = server.Serve(listener) }()
	return path
}
