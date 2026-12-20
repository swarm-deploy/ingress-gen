package nginx

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/swarm-deploy/ingress-gen/internal/source"
	"github.com/swarm-deploy/ingress-gen/pkg/httproutes"
)

func TestGenerateGolden(t *testing.T) {
	t.Parallel()
	fixture := "../../examples/routes"
	golden, err := os.ReadFile(filepath.Join(fixture, "nginx.generated.conf"))
	require.NoError(t, err)
	for _, caseData := range []struct {
		file string
		read func(string) (httproutes.Services, error)
	}{
		{"services.yaml", source.Standalone}, {"compose.yaml", source.Compose}, {"stacks.yaml", source.Stacks},
	} {
		t.Run(caseData.file, func(t *testing.T) {
			t.Parallel()
			services, err := caseData.read(filepath.Join(fixture, caseData.file))
			require.NoError(t, err)
			for range 8 {
				output, err := Generate(services, "")
				require.NoError(t, err)
				require.Equal(t, golden, output)
			}
			actual, err := Generate(services, "nginx.conf.tmpl")
			require.NoError(t, err)
			assert.Equal(t, golden, actual)
			actual, err = Generate(services, filepath.Join(fixture, "custom.conf.tmpl"))
			require.NoError(t, err)
			assert.Contains(t, string(actual), "client_max_body_size 25m;")
		})
	}
}
