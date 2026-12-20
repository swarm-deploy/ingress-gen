package httproutes

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		route Route
		want  string
	}{
		{"default prefix", Route{URL: "https://example.org/tg/as"}, ""},
		{"wildcard", Route{URL: "https://*.internal.example.org"}, ""},
		{"exact slash", Route{URL: "http://example.org/path/", PathType: Exact}, ""},
		{"redirect query", Route{URL: "http://old.example.org", Redirect: "https://example.org/a?x=a=b"}, ""},
		{"port", Route{URL: "https://example.org:443"}, "url"},
		{"userinfo", Route{URL: "https://user@example.org"}, "url"},
		{"query", Route{URL: "https://example.org/?x=1"}, "url"},
		{"fragment", Route{URL: "https://example.org/#"}, "url"},
		{"escaped semicolon", Route{URL: "https://example.org/a%3b"}, "url"},
		{"traversal", Route{URL: "https://example.org/a/../b"}, "url"},
		{"directive", Route{URL: "https://example.org/a;}include"}, "url"},
		{"variable", Route{URL: "https://example.org", Rewrite: "/$uri"}, "rewrite"},
		{"cert traversal", Route{URL: "https://example.org", CertName: "../private"}, "certName"},
		{"HTTP certificate", Route{URL: "http://example.org", CertName: "default"}, "certName"},
		{"wrong path type", Route{URL: "http://example.org", PathType: "regex"}, "pathType"},
		{"rewrite and redirect", Route{URL: "http://example.org", Redirect: "https://other.example.org", Rewrite: "/"}, "redirect"},
		{"redirect loop", Route{URL: "http://example.org/a", Redirect: "http://example.org/a/b"}, "redirect"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := Validate(Services{"app": {Port: 80, Routes: map[string]Route{"main": tc.route}}})
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.want)
			assert.ErrorContains(t, err, `service "app" route "main"`)
		})
	}
}

func TestRedirectResolution(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, from, to string
		other          Route
		loop           bool
	}{
		{"wildcard loop", "http://*.example.org", "http://www.example.org", Route{}, true},
		{"exact host wins", "http://*.example.org", "http://www.example.org", Route{URL: "http://www.example.org"}, false},
		{"longest wildcard wins", "http://*.example.org", "http://www.eu.example.org", Route{URL: "http://*.eu.example.org"}, false},
		{"wildcard excludes apex", "http://*.example.org", "http://example.org", Route{}, false},
		{"nested prefix", "https://example.org", "https://example.org/app/", Route{URL: "https://example.org/app"}, false},
		{"exact path", "https://example.org", "https://example.org/app", Route{URL: "https://example.org/app", PathType: Exact}, false},
		{"exact excludes children", "https://example.org", "https://example.org/app/x", Route{URL: "https://example.org/app/", PathType: Exact}, true},
		{"segment boundary", "https://example.org", "https://example.org/apple", Route{URL: "https://example.org/app"}, true},
		{"automatic HTTPS upgrade", "https://*.example.org", "http://www.example.org", Route{}, true},
		{"HTTP only host does not serve TLS", "http://*.example.org", "https://www.example.org", Route{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			services := Services{"old": {Routes: map[string]Route{"root": {URL: tc.from, Redirect: tc.to}}}}
			if tc.other.URL != "" {
				services["web"] = Service{Port: 80, Routes: map[string]Route{"app": tc.other}}
			}
			err := Validate(services)
			if tc.loop {
				require.ErrorContains(t, err, `service "old" route "root": redirect: destination returns to this route`)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestRouteInteractions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		other Route
		want  string
	}{
		{"nested prefix", Route{URL: "https://example.org/foo/bar"}, ""},
		{"generated exact", Route{URL: "https://example.org/foo", PathType: Exact}, "conflicting location"},
		{"normalized prefix", Route{URL: "https://example.org/foo/"}, "conflicting location"},
		{"generated trailing prefix", Route{URL: "https://example.org/foo/", PathType: Exact}, "conflicting location"},
		{"different certificates", Route{URL: "https://example.org/b", CertName: "other"}, "conflicting certificates"},
		{"mixed schemes", Route{URL: "http://example.org/b"}, "HTTP conflicts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := Validate(Services{
				"app":   {Port: 80, Routes: map[string]Route{"main": {URL: "https://EXAMPLE.org/foo"}}},
				"other": {Port: 90, Routes: map[string]Route{"side": tc.other}},
			})
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestParseLabels(t *testing.T) {
	t.Parallel()
	got, err := ParseLabels(map[string]string{
		"http.port":                 "65535",
		"http.routes.test.url":      "https://example.org/web",
		"http.routes.test.pathType": "exact",
		"http.routes.test.rewrite":  "/",
		"http.routes.test.certName": "web",
		"VIRTUAL_HOST":              "ignored",
		"http.url":                  "ignored",
	})
	require.NoError(t, err)
	assert.Equal(t, Service{Port: 65535, Routes: map[string]Route{
		"test": {URL: "https://example.org/web", PathType: Exact, Rewrite: "/", CertName: "web"},
	}}, got)
	for _, tc := range []struct{ key, value, want string }{
		{"http.port", "0", "http.port"},
		{"http.port", "65536", "http.port"},
		{"http.routes.test.unknown", "x", "unknown route field"},
		{"http.routes.bad/id.url", "x", "expected http.routes"},
	} {
		_, err := ParseLabels(map[string]string{tc.key: tc.value})
		require.ErrorContains(t, err, tc.want)
	}
	require.NoError(t, Validate(Services{"app": {Routes: map[string]Route{
		"redirect": {URL: "http://old.example.org", Redirect: "https://example.org"},
	}}}))
	require.ErrorContains(t, Validate(Services{"app": {Routes: map[string]Route{
		"proxy": {URL: "https://example.org"},
	}}}), "requires a port")
}
