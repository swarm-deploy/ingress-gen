// Package nginx renders nginx configurations and applies runtime revisions.
package nginx

import (
	"bytes"
	_ "embed"
	"fmt"
	"maps"
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/template"

	"github.com/swarm-deploy/ingress-gen/pkg/httproutes"
)

//go:embed nginx.conf.tmpl
var defaultTemplate string

// Model is the versioned template data for an nginx http fragment.
type Model struct {
	// Upstreams is sorted by Name.
	Upstreams []Upstream
	// Servers is sorted by Hostname.
	Servers []Server
}

// Upstream defines a named backend with a DNS endpoint.
type Upstream struct {
	// Name is the nginx upstream identifier.
	Name string
	// Address is the backend host and port.
	Address string
}

// Server groups all routes for one public hostname.
type Server struct {
	// Hostname is the lowercase name, including any leading wildcard.
	Hostname string
	// TLS enables HTTPS and the automatic HTTP redirect.
	TLS bool
	// Certificate is the absolute combined PEM path, empty for HTTP.
	Certificate string
	// Fallback404 returns 404 from unmatched paths.
	Fallback404 bool
	// Locations is sorted by Path and Exact.
	Locations []Location
}

// Location is one rendered nginx location.
type Location struct {
	// Path is the matching request path.
	Path string
	// Exact enables nginx's exact matching modifier.
	Exact bool
	// Upstream identifies the backend, empty for redirects.
	Upstream string
	// Rewrite is a proxy_pass URI replacement, empty to preserve the URI.
	Rewrite string
	// Redirect is a fixed 302 destination, empty for proxy routes.
	Redirect string
}

// Generate validates and renders the fragment into memory.
func Generate(services httproutes.Services, templatePath string) ([]byte, error) {
	if err := httproutes.Validate(services); err != nil {
		return nil, err
	}
	name, body := "embedded nginx.conf.tmpl", defaultTemplate
	if templatePath != "" {
		name = templatePath
		data, err := os.ReadFile(templatePath)
		if err != nil {
			return nil, fmt.Errorf("read template: %w", err)
		}
		body = string(data)
	}
	if strings.TrimSpace(body) == "" {
		return nil, fmt.Errorf("parse template %q: empty template", name)
	}
	tmpl, err := template.New(name).Option("missingkey=error").Parse(body)
	if err != nil {
		return nil, fmt.Errorf("parse template: %w", err)
	}
	var output bytes.Buffer
	if err := tmpl.Execute(&output, buildModel(services)); err != nil {
		return nil, fmt.Errorf("execute template: %w", err)
	}
	if len(bytes.TrimSpace(output.Bytes())) == 0 {
		return nil, fmt.Errorf("execute template %q: empty output", name)
	}
	return output.Bytes(), nil
}

func buildModel(services httproutes.Services) Model {
	var model Model
	hosts := make(map[string]*Server)
	for _, name := range slices.Sorted(maps.Keys(services)) {
		service := services[name]
		upstream := ""
		for _, route := range service.Routes {
			if route.Redirect == "" {
				upstream = "backend_" + strings.ToLower(fmt.Sprintf("%x", name))
				model.Upstreams = append(model.Upstreams, Upstream{
					Name: upstream, Address: net.JoinHostPort(name, strconv.Itoa(service.Port)),
				})
				break
			}
		}
		for _, route := range service.Routes {
			u, _ := url.Parse(route.URL) // Validated before building the model.
			host := strings.ToLower(u.Host)
			server := hosts[host]
			if server == nil {
				server = &Server{Hostname: host, TLS: u.Scheme == "https", Fallback404: true}
				if server.TLS {
					cert := route.CertName
					if cert == "" {
						cert = "default"
					}
					server.Certificate = "/runtime/current/" + cert + ".pem"
				}
				hosts[host] = server
			}
			matches := locations(route, u.Path, upstream)
			if matches[0].Path == "/" && !matches[0].Exact {
				server.Fallback404 = false
			}
			server.Locations = append(server.Locations, matches...)
		}
	}
	for _, host := range slices.Sorted(maps.Keys(hosts)) {
		server := hosts[host]
		slices.SortFunc(server.Locations, func(a, b Location) int {
			if c := strings.Compare(a.Path, b.Path); c != 0 {
				return c
			}
			if a.Exact {
				return -1
			}
			return 1
		})
		model.Servers = append(model.Servers, *server)
	}
	slices.SortFunc(model.Upstreams, func(a, b Upstream) int { return strings.Compare(a.Name, b.Name) })
	return model
}

func locations(route httproutes.Route, path, upstream string) []Location {
	base := Location{Path: path, Rewrite: route.Rewrite, Redirect: route.Redirect, Upstream: upstream}
	if route.Redirect != "" {
		base.Upstream = ""
	}
	if route.PathType == httproutes.Exact {
		base.Exact = true
		if base.Path == "" {
			base.Path = "/"
		}
		return []Location{base}
	}
	prefix := strings.TrimRight(path, "/")
	match := base
	match.Path = prefix + "/"
	if match.Rewrite != "" {
		match.Rewrite = strings.TrimRight(match.Rewrite, "/") + "/"
	}
	if prefix == "" {
		return []Location{match}
	}
	base.Path, base.Exact = prefix, true
	return []Location{base, match}
}
