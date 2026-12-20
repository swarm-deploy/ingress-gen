// The backend echoes requests observed through nginx in the Docker integration suite.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

func main() {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.EqualFold(r.Header.Get("Upgrade"), "websocket"):
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err == nil {
				defer func() { _ = conn.Close() }()
				websocket(rw)
			}
		case r.URL.Path == "/hold":
			w.Header().Set("X-Accel-Buffering", "no")
			_, _ = fmt.Fprint(w, "started\n")
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-time.After(14 * time.Second):
				_, _ = fmt.Fprint(w, "finished\n")
			}
		default:
			body, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(500)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"backend": os.Getenv("BACKEND"),
				"host":    r.Host, "uri": r.RequestURI, "method": r.Method, "body": string(body),
				"forwardedProto": r.Header.Get("X-Forwarded-Proto"),
			})
		}
	})
	server := &http.Server{Addr: ":8080", Handler: handler, ReadHeaderTimeout: time.Second}
	if err := server.ListenAndServe(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func websocket(rw *bufio.ReadWriter) {
	// RFC 6455's fixed example challenge is supplied by the test client.
	_, _ = fmt.Fprint(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n\r\n")
	_, _ = rw.Write([]byte{0x81, 0x02, 'o', 'k'})
	_ = rw.Flush()
}
