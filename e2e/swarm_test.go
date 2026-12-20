//go:build swarm_e2e

package e2e

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/swarm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/swarm-deploy/dockertester"
	"github.com/swarm-deploy/ingress-gen/internal/nginx"
	"github.com/swarm-deploy/ingress-gen/internal/source"
	"github.com/swarm-deploy/ingress-gen/internal/testcert"
	"github.com/swarm-deploy/ingress-gen/pkg/httproutes"
)

const generated = "/input/nginx.generated.conf"

type fixture struct {
	t                                            *testing.T
	ctx                                          context.Context
	docker                                       *dockertester.Tester
	prefix, node, network, runtime, control      string
	nginxImage, jobImage, backendImage, endpoint string
	httpPort, tlsPort                            uint32
	ca                                           testcert.CA
	bridge                                       bool
	services                                     []func(context.Context) error
	resources                                    []func(context.Context) error
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	t.Cleanup(cancel)
	f := &fixture{
		t: t, ctx: ctx, prefix: fmt.Sprintf("ig-%d", time.Now().UnixNano()),
		docker:     dockertester.MustNewTester(t),
		nginxImage: os.Getenv("INGRESS_E2E_NGINX"), jobImage: os.Getenv("INGRESS_E2E_IMAGE"),
		backendImage: os.Getenv("INGRESS_E2E_BACKEND"), endpoint: os.Getenv("INGRESS_E2E_HOST"),
		ca: testcert.NewCA(t),
	}
	if f.endpoint == "" {
		f.endpoint = "127.0.0.1"
	}
	require.NotEmpty(t, f.jobImage, "use make e2e")
	require.NotEmpty(t, f.nginxImage, "use make e2e")
	require.NotEmpty(t, f.backendImage, "use make e2e")
	t.Cleanup(func() { assert.NoError(t, f.docker.Close()) })
	t.Cleanup(func() {
		for _, cleanup := range slices.Backward(f.services) {
			f.clean(cleanup)
		}
		for _, cleanup := range slices.Backward(f.resources) {
			f.clean(cleanup)
		}
	})
	f.docker.Swarm().RequireSwarmMode(ctx, t)
	f.node = strings.TrimSpace(f.cli(nil, "info", "--format", "{{.Swarm.NodeID}}"))
	f.runtime, f.control = f.prefix+"-runtime", f.prefix+"-control"
	var err error
	f.bridge = os.Getenv("INGRESS_E2E_NETWORK_DRIVER") == "bridge"
	if f.bridge {
		// A Swarm-scoped bridge supports the same one-node job checks when
		// the local Docker kernel cannot create a VXLAN device.
		f.network = strings.TrimSpace(f.cli(nil, "network", "create", "--driver", "bridge", "--scope", "swarm", "--attachable", f.prefix))
	} else {
		f.network, err = f.docker.Network().CreateSwarmOverlay(ctx, f.prefix)
		require.NoError(t, err)
	}
	f.resources = append(f.resources, func(ctx context.Context) error { return f.docker.Network().Delete(ctx, f.network) })
	for _, name := range []string{f.runtime, f.control} {
		require.NoError(t, f.docker.Volume().CreateLocal(ctx, name))
		f.resources = append(f.resources, func(ctx context.Context) error { return f.docker.Volume().Delete(ctx, name) })
	}
	f.httpPort, err = dockertester.FreeTCPPort()
	require.NoError(t, err)
	f.tlsPort, err = dockertester.FreeTCPPort()
	require.NoError(t, err)
	return f
}

func (f *fixture) clean(cleanup func(context.Context) error) {
	f.t.Helper()
	deadline, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var err error
	for deadline.Err() == nil {
		if err = cleanup(deadline); err == nil {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	assert.NoError(f.t, err)
}

func (f *fixture) cli(data []byte, args ...string) string {
	f.t.Helper()
	cmd := exec.CommandContext(f.ctx, "docker", args...)
	if data != nil {
		cmd.Stdin = strings.NewReader(string(data))
	}
	out, err := cmd.CombinedOutput()
	require.NoError(f.t, err, "docker %s: %s", strings.Join(args, " "), out)
	return string(out)
}

func (f *fixture) config(name, target string, data []byte) *swarm.ConfigReference {
	f.t.Helper()
	name = f.prefix + "-" + name
	id := strings.TrimSpace(f.cli(data, "config", "create", name, "-"))
	f.resources = append(f.resources, func(ctx context.Context) error {
		return exec.CommandContext(ctx, "docker", "config", "rm", id).Run()
	})
	return &swarm.ConfigReference{
		ConfigID: id, ConfigName: name,
		File: &swarm.ConfigReferenceFileTarget{Name: target, UID: "0", GID: "0", Mode: 0444},
	}
}

func (f *fixture) secret(name string, data []byte) *swarm.SecretReference {
	f.t.Helper()
	name = f.prefix + "-" + name
	id, err := f.docker.Secret().CreateSecret(f.ctx, name, data)
	require.NoError(f.t, err)
	f.resources = append(f.resources, func(ctx context.Context) error { return f.docker.Secret().Delete(ctx, id) })
	ref := dockertester.SecretRef("default.pem", name, id)
	ref.File.Mode = 0400
	return ref
}

func (f *fixture) deploy(name, image string, c swarm.ContainerSpec, job bool, ports ...swarm.PortConfig) string {
	f.t.Helper()
	c.Image = image
	spec := swarm.ServiceSpec{
		Annotations: swarm.Annotations{Name: f.prefix + "-" + name},
		TaskTemplate: swarm.TaskSpec{
			ContainerSpec: &c,
			Placement:     &swarm.Placement{Constraints: []string{"node.id==" + f.node}},
			RestartPolicy: &swarm.RestartPolicy{Condition: swarm.RestartPolicyConditionNone},
			Networks:      []swarm.NetworkAttachmentConfig{{Target: f.network, Aliases: []string{name}}},
		},
	}
	if job {
		spec.Mode = swarm.ServiceMode{ReplicatedJob: &swarm.ReplicatedJob{MaxConcurrent: new(uint64(1)), TotalCompletions: new(uint64(1))}}
	} else {
		spec.Mode = swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: new(uint64(1))}}
	}
	if len(ports) != 0 {
		spec.EndpointSpec = &swarm.EndpointSpec{Ports: ports}
	}
	id, err := f.docker.Service().Deploy(f.ctx, spec)
	require.NoError(f.t, err)
	f.services = append(f.services, func(ctx context.Context) error { return f.docker.Service().DeleteAndWait(ctx, id) })
	return id
}

func (f *fixture) startNginx() string {
	f.t.Helper()
	bootstrap, err := os.ReadFile("../examples/swarm/nginx.conf")
	require.NoError(f.t, err)
	config := f.config("bootstrap", "/etc/nginx/nginx.conf", bootstrap)
	return f.deploy("nginx", f.nginxImage, swarm.ContainerSpec{
		Command: []string{"/bin/sh", "-ec", "umask 077; chmod 0700 /control; exec nginx -l unix:/control/nginx.sock -g 'daemon off;'"},
		Configs: []*swarm.ConfigReference{config},
		Mounts: []mount.Mount{
			{Type: mount.TypeVolume, Source: f.runtime, Target: "/runtime", ReadOnly: true},
			{Type: mount.TypeVolume, Source: f.control, Target: "/control"},
		},
	}, false,
		swarm.PortConfig{TargetPort: 80, PublishedPort: f.httpPort, PublishMode: swarm.PortConfigPublishModeHost},
		swarm.PortConfig{TargetPort: 443, PublishedPort: f.tlsPort, PublishMode: swarm.PortConfigPublishModeHost},
	)
}

func (f *fixture) startJob(config *swarm.ConfigReference, secret *swarm.SecretReference) string {
	f.t.Helper()
	return f.deploy("export", f.jobImage, swarm.ContainerSpec{
		Args:    []string{"nginx", "export"},
		Configs: []*swarm.ConfigReference{config}, Secrets: []*swarm.SecretReference{secret},
		Mounts: []mount.Mount{
			{Type: mount.TypeVolume, Source: f.runtime, Target: "/runtime"},
			{Type: mount.TypeVolume, Source: f.control, Target: "/control"},
		},
	}, true)
}

func (f *fixture) startBackends() {
	f.t.Helper()
	for _, name := range []string{"web_frontend", "seo_content", "assistants_gateway", "infra-gate_pomerium"} {
		if f.bridge {
			// A Swarm-scoped bridge does not publish DNS names for its Swarm tasks.
			id := strings.TrimSpace(f.cli(nil, "run", "--detach", "--name", f.prefix+"-"+name,
				"--network", f.network, "--network-alias", name, "--env", "BACKEND="+name, f.backendImage))
			f.services = append(f.services, func(ctx context.Context) error {
				return exec.CommandContext(ctx, "docker", "rm", "-f", id).Run()
			})
			continue
		}
		id := f.deploy(name, f.backendImage, swarm.ContainerSpec{Env: []string{"BACKEND=" + name}}, false)
		ctx, cancel := context.WithTimeout(f.ctx, 20*time.Second)
		_, err := f.docker.Service().WaitRunningTasks(ctx, id, 1)
		cancel()
		require.NoError(f.t, err)
	}
}

func (f *fixture) waitJob(id string, previous *swarm.Task, success bool) swarm.Task {
	f.t.Helper()
	var observed swarm.Task
	last := "no task"
	completed := assert.Eventually(f.t, func() bool {
		state, err := f.docker.Service().Snapshot(f.ctx, id)
		if err != nil {
			last = err.Error()
			return false
		}
		if state.Service.JobStatus == nil {
			last = "no job status"
			return false
		}
		iteration := state.Service.JobStatus.JobIteration.Index
		for _, task := range state.Tasks {
			if task.JobIteration == nil || task.JobIteration.Index != iteration {
				continue
			}
			last = fmt.Sprintf("task=%s iteration=%d state=%s error=%s", task.ID, iteration, task.Status.State, task.Status.Err)
			if previous != nil && (task.ID == previous.ID || iteration <= previous.JobIteration.Index) {
				continue
			}
			if task.Status.State == swarm.TaskStateComplete || task.Status.State == swarm.TaskStateFailed ||
				task.Status.State == swarm.TaskStateRejected {
				observed = task
				return true
			}
		}
		return false
	}, 45*time.Second, 200*time.Millisecond)
	f.t.Logf("job %s %s", id, last)
	require.True(f.t, completed, "job %s did not reach new terminal iteration: %s", id, last)
	if success {
		require.Equal(f.t, swarm.TaskStateComplete, observed.Status.State)
		require.Zero(f.t, observed.Status.ContainerStatus.ExitCode)
	} else {
		require.Equal(f.t, swarm.TaskStateFailed, observed.Status.State)
		require.NotZero(f.t, observed.Status.ContainerStatus.ExitCode)
	}
	return observed
}

type identity struct {
	Version                 uint64
	Task, Container, Master string
}

func (f *fixture) identity(id string) identity {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, 20*time.Second)
	defer cancel()
	_, err := f.docker.Service().WaitRunningTasks(ctx, id, 1)
	require.NoError(f.t, err)
	snapshot, err := f.docker.Service().Snapshot(f.ctx, id)
	require.NoError(f.t, err)
	for _, task := range snapshot.Tasks {
		if task.Status.State == swarm.TaskStateRunning && task.DesiredState == swarm.TaskStateRunning {
			cid := task.Status.ContainerStatus.ContainerID
			master := f.cli(nil, "exec", cid, "sh", "-ec", `p=$(cat /var/run/nginx.pid); printf '%s ' "$p"; awk '{print $22}' "/proc/$p/stat"`)
			id := identity{snapshot.Service.Version.Index, task.ID, cid, strings.TrimSpace(master)}
			require.Len(f.t, strings.Fields(id.Master), 2)
			f.t.Logf("nginx version=%d task=%s container=%s master_pid/start_ticks=%s", id.Version, id.Task, id.Container, id.Master)
			return id
		}
	}
	f.t.Fatal("running nginx task missing")
	return identity{}
}

func (f *fixture) client(scheme, hostname string) *http.Client {
	port := f.tlsPort
	if scheme == "http" {
		port = f.httpPort
	}
	dialer := net.Dialer{Timeout: time.Second}
	return &http.Client{
		Timeout: 20 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			TLSClientConfig:   &tls.Config{RootCAs: f.ca.Roots, ServerName: hostname, MinVersion: tls.VersionTLS12},
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, network, net.JoinHostPort(f.endpoint, strconv.FormatUint(uint64(port), 10)))
			},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (f *fixture) request(scheme, host, path, method, body string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(f.ctx, method, scheme+"://"+host+path, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	return f.client(scheme, host).Do(req)
}

func serial(resp *http.Response) int64 {
	if resp.TLS != nil && len(resp.TLS.PeerCertificates) != 0 && !resp.TLS.DidResume {
		return resp.TLS.PeerCertificates[0].SerialNumber.Int64()
	}
	return 0
}

func (f *fixture) awaitHTTPS(path string, cert int64, status int) {
	f.t.Helper()
	last := ""
	ok := assert.Eventually(f.t, func() bool {
		resp, err := f.request("https", "api.example.org", path, "GET", "")
		if err != nil {
			last = err.Error()
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		last = fmt.Sprintf("serial=%d status=%d", serial(resp), resp.StatusCode)
		return serial(resp) == cert && status == resp.StatusCode
	}, 20*time.Second, 200*time.Millisecond)
	require.True(f.t, ok, "HTTPS %s did not serve serial %d and status %d: %s", path, cert, status, last)
}

func (f *fixture) hold() func() {
	f.t.Helper()
	resp, err := f.request("https", "api.example.org", "/tg/as/hold", "GET", "")
	require.NoError(f.t, err)
	require.Equal(f.t, 200, resp.StatusCode)
	reader := bufio.NewReader(resp.Body)
	first, err := reader.ReadString('\n')
	require.NoError(f.t, err)
	require.Equal(f.t, "started\n", first)
	done := make(chan struct{})
	var result []byte
	var readErr error
	go func() {
		defer close(done)
		defer func() { _ = resp.Body.Close() }()
		result, readErr = io.ReadAll(reader)
	}()
	return func() {
		f.t.Helper()
		select {
		case <-done:
			f.t.Fatal("long request finished before reload was observed")
		default:
		}
		<-done
		require.NoError(f.t, readErr)
		require.Equal(f.t, "finished\n", string(result))
		f.t.Log("long request started before reload and completed afterward")
	}
}

func (f *fixture) continuous() func() {
	f.t.Helper()
	stop := make(chan struct{})
	done := make(chan struct{})
	var count, failures int
	var lastFailure string
	var once sync.Once
	go func() {
		defer close(done)
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
			}
			count++
			resp, err := f.request("https", "api.example.org", "/tg/as?continuous=1", "POST", "payload")
			if err != nil {
				failures++
				lastFailure = err.Error()
				continue
			}
			var received map[string]string
			err = json.NewDecoder(resp.Body).Decode(&received)
			_ = resp.Body.Close()
			if err != nil || resp.StatusCode != 200 || serial(resp) < 101 || serial(resp) > 102 ||
				received["uri"] != "/?continuous=1" || received["body"] != "payload" {
				failures++
				lastFailure = fmt.Sprintf("status=%d cert=%d backend=%v err=%v", resp.StatusCode, serial(resp), received, err)
			}
		}
	}()
	stopTraffic := func() { once.Do(func() { close(stop); <-done }) }
	f.t.Cleanup(stopTraffic)
	return func() {
		stopTraffic()
		f.t.Logf("continuous traffic: %d requests, %d failures", count, failures)
		require.Positive(f.t, count)
		require.Zero(f.t, failures, lastFailure)
	}
}

func TestSwarmRotation(t *testing.T) {
	f := newFixture(t)
	f.startBackends()
	nginxID := f.startNginx()
	before := f.identity(nginxID)
	f.cli(nil, "exec", before.Container, "nginx", "-t")
	f.cli(nil, "exec", before.Container, "test", "!", "-e", "/runtime/current")
	services, err := source.Standalone("../examples/routes/services.yaml")
	require.NoError(t, err)
	// Exercise server_names_hash with a name too long for a default 64-byte bucket.
	services["legacy"] = httproutes.Service{Routes: map[string]httproutes.Route{
		"long": {URL: "http://customer-portal-staging-europe-west.internal.example.org", Redirect: "https://example.org"},
	}}
	defaultConfig := f.render(services, "")
	bootstrap := f.config("initial", generated, defaultConfig)
	pemA := f.ca.Issue(t, 101, hostnames...)
	pemB := f.ca.Issue(t, 102, hostnames...)
	a := f.secret("a", pemA)
	b := f.secret("b", pemB)
	job := f.startJob(bootstrap, a)
	first := f.waitJob(job, nil, true)
	f.awaitHTTPS("/tg/as", 101, 200)
	f.cli(nil, "exec", before.Container, "nginx", "-t")
	f.checkRoutes()

	continuous := f.continuous()
	checkLong := f.hold()
	start := time.Now()
	f.cli(nil, "service", "update", "--detach=true", "--secret-rm", a.SecretName,
		"--secret-add", "source="+b.SecretName+",target=default.pem,mode=0400", job)
	second := f.waitJob(job, &first, true)
	f.awaitHTTPS("/tg/as", 102, 200)
	f.t.Logf("serial 101 → 102 verified after %s", time.Since(start).Round(time.Millisecond))
	require.Equal(t, before, f.identity(nginxID))
	checkLong()

	checkLong = f.hold()
	service := services["assistants_gateway"]
	service.Routes["new"] = sourceRoute("https://api.example.org/added", "/new")
	service.Routes["versioned"] = sourceRoute("https://api.example.org/versioned", "/v2/")
	updated := f.config("routes", generated, f.render(services, "../examples/routes/custom.conf.tmpl"))
	f.updateConfig(job, bootstrap, updated)
	third := f.waitJob(job, &second, true)
	f.awaitHTTPS("/added", 102, 200)
	f.strictProxy("api.example.org", "/added", "GET", "", "/new", "assistants_gateway")
	f.strictProxy("api.example.org", "/versioned", "POST", "payload", "/v2/", "assistants_gateway")
	f.strictProxy("api.example.org", "/versioned/", "POST", "payload", "/v2/", "assistants_gateway")
	f.strictProxy("api.example.org", "/versioned/foo?x=1", "POST", "payload", "/v2/foo?x=1", "assistants_gateway")
	require.Equal(t, before, f.identity(nginxID))
	f.cli(nil, "exec", before.Container, "nginx", "-t")
	checkLong()
	continuous()

	active := f.cli(nil, "exec", before.Container, "readlink", "/runtime/current")
	badPEM := f.secret("bad", []byte("INVALID-PEM-E2E"))
	f.updateSecret(job, b, badPEM)
	fourth := f.waitJob(job, &third, false)
	require.Equal(t, active, f.cli(nil, "exec", before.Container, "readlink", "/runtime/current"))
	leaf, _ := pem.Decode(pemB)
	_, wrongKey := pem.Decode(pemA)
	mismatch := f.secret("mismatch", append(pem.EncodeToMemory(leaf), wrongKey...))
	f.updateSecret(job, badPEM, mismatch)
	fifth := f.waitJob(job, &fourth, false)
	require.Equal(t, active, f.cli(nil, "exec", before.Container, "readlink", "/runtime/current"))
	f.updateSecret(job, mismatch, b)
	sixth := f.waitJob(job, &fifth, true)
	active = f.cli(nil, "exec", before.Container, "readlink", "/runtime/current")

	invalid := f.config("syntax", generated, []byte("worker_processes 1;\n"))
	f.updateConfig(job, updated, invalid)
	seventh := f.waitJob(job, &sixth, false)
	logs := f.cli(nil, "service", "logs", "--raw", seventh.ID)
	require.Contains(t, logs, "HTTP 422")
	require.Equal(t, active, f.cli(nil, "exec", before.Container, "readlink", "/runtime/current"))
	f.awaitHTTPS("/added", 102, 200)
	require.Equal(t, before, f.identity(nginxID))
	f.cli(nil, "service", "update", "--detach=true", "--force", nginxID)
	require.Eventually(t, func() bool {
		state, err := f.docker.Service().Snapshot(f.ctx, nginxID)
		if err != nil {
			return false
		}
		for _, task := range state.Tasks {
			if task.ID != before.Task && task.Status.State == swarm.TaskStateRunning {
				return true
			}
		}
		return false
	}, 25*time.Second, 200*time.Millisecond)
	f.awaitHTTPS("/added", 102, 200)
	t.Log("rollback persisted through a separate nginx restart")

	f.updateConfig(job, invalid, updated)
	eighth := f.waitJob(job, &seventh, true)
	f.awaitHTTPS("/added", 102, 200)
	identical := f.config("identical", generated, f.render(services, "../examples/routes/custom.conf.tmpl"))
	f.updateConfig(job, updated, identical)
	f.waitJob(job, &eighth, true)
	f.awaitHTTPS("/added", 102, 200)
}

func TestSwarmJobBeforeNginx(t *testing.T) {
	f := newFixture(t)
	services, err := source.Standalone("../examples/routes/services.yaml")
	require.NoError(t, err)
	config := f.config("initial", generated, f.render(services, ""))
	secret := f.secret("cert", f.ca.Issue(t, 101, hostnames...))
	job := f.startJob(config, secret)
	// A replicated job targets completion. Its task can already be running
	// while the desired state differs from a replicated service's RUNNING.
	require.Eventually(t, func() bool {
		state, err := f.docker.Service().Snapshot(f.ctx, job)
		if err != nil {
			return false
		}
		for _, task := range state.Tasks {
			if task.Status.State == swarm.TaskStateRunning {
				return true
			}
		}
		return false
	}, 15*time.Second, 100*time.Millisecond, "export task did not start before nginx")
	nginxID := f.startNginx()
	f.waitJob(job, nil, true)
	f.awaitHTTPS("/unmatched", 101, 404)
	id := f.identity(nginxID)
	f.cli(nil, "exec", id.Container, "nginx", "-t")
}

var hostnames = []string{
	"example.org", "www.example.org", "api.example.org", "gate.example.org",
	"internal.example.org", "*.internal.example.org",
}

func sourceRoute(url, rewrite string) httproutes.Route {
	return httproutes.Route{URL: url, Rewrite: rewrite}
}

func (f *fixture) render(services httproutes.Services, template string) []byte {
	f.t.Helper()
	// The echo image listens on one port; use the production routes and
	// target that port for every backend in the isolated overlay.
	testServices := maps.Clone(services)
	for name, service := range testServices {
		service.Port = 8080
		testServices[name] = service
	}
	out, err := nginx.Generate(testServices, template)
	require.NoError(f.t, err)
	return out
}

func (f *fixture) updateConfig(job string, old, updated *swarm.ConfigReference) {
	f.t.Helper()
	f.cli(nil, "service", "update", "--detach=true", "--config-rm", old.ConfigName,
		"--config-add", "source="+updated.ConfigName+",target="+generated, job)
}

func (f *fixture) updateSecret(job string, old, updated *swarm.SecretReference) {
	f.t.Helper()
	f.cli(nil, "service", "update", "--detach=true", "--secret-rm", old.SecretName,
		"--secret-add", "source="+updated.SecretName+",target=default.pem,mode=0400", job)
}

func (f *fixture) strictProxy(host, path, method, body, uri, backend string) {
	f.t.Helper()
	resp, err := f.request("https", host, path, method, body)
	require.NoError(f.t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(f.t, 200, resp.StatusCode, path)
	var got map[string]string
	require.NoError(f.t, json.NewDecoder(resp.Body).Decode(&got))
	require.Equal(f.t, map[string]string{
		"backend": backend, "host": host, "uri": uri, "method": method,
		"body": body, "forwardedProto": "https",
	}, got)
}

func (f *fixture) checkRoutes() {
	f.t.Helper()
	for _, test := range []struct{ host, path, method, body, uri, backend string }{
		{"api.example.org", "/tg/as", "POST", "hello", "/", "assistants_gateway"},
		{"api.example.org", "/tg/as/", "POST", "hello", "/", "assistants_gateway"},
		{"api.example.org", "/tg/as/foo?x=1", "POST", "hello", "/foo?x=1", "assistants_gateway"},
		{"example.org", "/sitemap.xml", "GET", "", "/sitemaps/sitemap.xml", "seo_content"},
		{"example.org", "/sitemap.xml/", "GET", "", "/sitemap.xml/", "web_frontend"},
		{"example.org", "/sitemaps/123.xml", "GET", "", "/sitemaps/123.xml", "seo_content"},
		{"grafana.internal.example.org", "/", "GET", "", "/", "infra-gate_pomerium"},
	} {
		f.strictProxy(test.host, test.path, test.method, test.body, test.uri, test.backend)
	}
	for _, test := range []struct {
		scheme, host, uri, redirect string
		status                      int
	}{
		{"https", "api.example.org", "/tg/aside", "", 404},
		{"https", "api.example.org", "/web", "", 502},
		{"http", "unknown.example.org", "/", "", 404},
		{"http", "api.example.org", "/tg/as?q=1", "https://api.example.org/tg/as?q=1", 301},
		{"http", "old.example.org", "/old?q=1", "https://example.org", 302},
		{"http", "customer-portal-staging-europe-west.internal.example.org", "/", "https://example.org", 302},
		{"http", "legacy.example.org", "/old?q=1", "https://example.org", 302},
	} {
		resp, err := f.request(test.scheme, test.host, test.uri, "GET", "")
		require.NoError(f.t, err)
		_ = resp.Body.Close()
		require.Equal(f.t, test.status, resp.StatusCode, test.uri)
		require.Equal(f.t, test.redirect, resp.Header.Get("Location"))
	}
	_, err := f.request("https", "unknown.example.org", "/", "GET", "")
	require.Error(f.t, err)
	_, err = f.request("https", "deep.grafana.internal.example.org", "/", "GET", "")
	require.ErrorContains(f.t, err, "certificate is valid for")
	ws, err := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp",
		net.JoinHostPort(f.endpoint, strconv.FormatUint(uint64(f.tlsPort), 10)),
		&tls.Config{ServerName: "api.example.org", RootCAs: f.ca.Roots, MinVersion: tls.VersionTLS12})
	require.NoError(f.t, err)
	defer func() { _ = ws.Close() }()
	require.NoError(f.t, ws.SetDeadline(time.Now().Add(2*time.Second)))
	_, err = io.WriteString(ws, "GET /tg/as HTTP/1.1\r\nHost: api.example.org\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n")
	require.NoError(f.t, err)
	reader := bufio.NewReader(ws)
	resp, err := http.ReadResponse(reader, nil)
	require.NoError(f.t, err)
	require.Equal(f.t, 101, resp.StatusCode)
	require.Equal(f.t, "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=", resp.Header.Get("Sec-WebSocket-Accept"))
	data := make([]byte, 4)
	_, err = io.ReadFull(reader, data)
	require.NoError(f.t, err)
	require.Equal(f.t, []byte{0x81, 2, 'o', 'k'}, data)
}

func TestSwarmUnavailableSocket(t *testing.T) {
	f := newFixture(t)
	services, err := source.Standalone("../examples/swarm/services.yaml")
	require.NoError(t, err)
	config := f.config("initial", generated, f.render(services, ""))
	secret := f.secret("cert", f.ca.Issue(t, 101, hostnames...))
	job := f.startJob(config, secret)
	task := f.waitJob(job, nil, false)
	logs := f.cli(nil, "service", "logs", "--raw", task.ID)
	require.Contains(t, logs, "Unix socket is missing")
	require.NotContains(t, logs, "BEGIN PRIVATE KEY")
}
