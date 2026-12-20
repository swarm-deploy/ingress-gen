package source

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/swarm-deploy/ingress-gen/pkg/httproutes"
)

func TestInvalidSource(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		read func(string) (httproutes.Services, error)
		data string
		want string
	}{
		{"malformed", Standalone, "services: [", "decode YAML"},
		{"unknown standalone field", Standalone, "services: {app: {unknown: x}}", "unknown"},
		{"duplicate route", Standalone, "services: {app: {routes: {a: {}, a: {}}}}", "duplicate"},
		{"duplicate service", Compose, "services: {app: {}, app: {}}", "duplicate"},
		{"duplicate mapping label", Compose, "services: {app: {deploy: {labels: {http.port: 1, http.port: 2}}}}", "duplicate"},
		{"duplicate list label", Compose, "services: {app: {deploy: {labels: [http.port=1, http.port=2]}}}", "duplicate"},
		{"substitution", Compose, "services: {app: {deploy: {labels: {http.routes.a.url: '${URL}'}}}}", "variables"},
		{"missing list value", Compose, "services: {app: {deploy: {labels: [http.port]}}}", "requires a value"},
		{"multi document", Standalone, "services: {}\n---\nservices: {}\n", "exactly one"},
		{"absolute composeFile", Stacks, "stacks: [{name: app, composeFile: /app.yml}]", "relative composeFile"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "input.yaml")
			require.NoError(t, os.WriteFile(path, []byte(tc.data), 0600))
			_, err := tc.read(path)
			require.ErrorContains(t, err, tc.want)
			require.ErrorContains(t, err, path)
		})
	}
}

func TestComposeReadsOnlyDeployRoutes(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "compose.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`services:
  ignored:
    labels:
      http.routes.test.url: https://ignored.example.org
    deploy:
      labels:
        http.port: "8080"
  redirect:
    deploy:
      labels:
        - http.routes.main.url=http://old.example.org
        - http.routes.main.redirect=https://example.org/?x=1
        - com.other.key
`), 0600))
	got, err := Compose(path)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "https://example.org/?x=1", got["redirect"].Routes["main"].Redirect)
}
