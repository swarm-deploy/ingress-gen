// Package httproutes defines and validates service HTTP routing metadata.
package httproutes

import (
	"fmt"
	"maps"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// Services maps upstream DNS names to their routing configuration.
type Services map[string]Service

// Service identifies routes served by one backend.
type Service struct {
	// Port is the backend port for proxy routes.
	Port int `yaml:"port"`
	// Routes maps service-local identifiers to routes.
	Routes map[string]Route `yaml:"routes"`
}

// PathType determines how a route matches its path.
type PathType string

const (
	// Prefix matches complete path segments.
	Prefix PathType = "prefix"
	// Exact matches one complete path.
	Exact PathType = "exact"
)

// Route describes a proxy or redirect from one HTTP(S) URL.
type Route struct {
	// URL is the public HTTP(S) address.
	URL string `yaml:"url"`
	// PathType defaults to Prefix.
	PathType PathType `yaml:"pathType,omitempty"`
	// Rewrite replaces the matching path or prefix.
	Rewrite string `yaml:"rewrite,omitempty"`
	// Redirect is a fixed HTTP(S) destination.
	Redirect string `yaml:"redirect,omitempty"`
	// CertName is the HTTPS PEM alias and defaults to default.
	CertName string `yaml:"certName,omitempty"`
}

var (
	identifier = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$`)
	hostLabel  = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)
	safePath   = regexp.MustCompile(`^/[a-zA-Z0-9~_./-]*$`)
	safeQuery  = regexp.MustCompile(`^[a-zA-Z0-9~_.%+&=/:?,@!-]*$`)
)

// ValidCertName reports whether name is a safe PEM basename.
func ValidCertName(name string) bool { return identifier.MatchString(name) }

// Validate checks all routes and reserves their generated matching paths.
func Validate(services Services) error {
	hosts := make(map[string]*hostRoutes)
	var redirects []*redirect
	for _, name := range slices.Sorted(maps.Keys(services)) {
		service := services[name]
		if !validDNS(name, true) {
			return fmt.Errorf("service %q: invalid DNS name", name)
		}
		if service.Port < 0 || service.Port > 65535 {
			return fmt.Errorf("service %q port: must be in 1–65535 when set", name)
		}
		for _, id := range slices.Sorted(maps.Keys(service.Routes)) {
			route := service.Routes[id]
			if !identifier.MatchString(id) {
				return fmt.Errorf("service %q route %q: invalid identifier", name, id)
			}
			var dest *redirect
			if route.Redirect != "" {
				target, err := parseURL(route.Redirect, true)
				if err != nil {
					return fmt.Errorf("service %q route %q: redirect: %w", name, id, err)
				}
				dest = &redirect{service: name, id: id, target: target}
				redirects = append(redirects, dest)
			}
			if err := validateRoute(hosts, service.Port, route, dest); err != nil {
				return fmt.Errorf("service %q route %q: %w", name, id, err)
			}
		}
	}
	// A later service may own a more specific hostname or location.
	for _, dest := range redirects {
		if matchRedirect(hosts, dest.target) == dest {
			return fmt.Errorf("service %q route %q: redirect: destination returns to this route", dest.service, dest.id)
		}
	}
	return nil
}

type redirect struct {
	service, id string
	target      *url.URL
}

type location struct {
	exact    bool
	redirect *redirect
}

type hostRoutes struct {
	scheme string
	cert   string
	paths  map[string]location
}

func validateRoute(hosts map[string]*hostRoutes, port int, route Route, dest *redirect) error {
	u, err := parseURL(route.URL, false)
	if err != nil {
		return fmt.Errorf("url: %w", err)
	}
	if route.PathType != "" && route.PathType != Prefix && route.PathType != Exact {
		return fmt.Errorf("pathType: expected prefix or exact")
	}
	switch {
	case dest == nil && port == 0:
		return fmt.Errorf("port: proxy route requires a port in 1–65535")
	case dest != nil && route.Rewrite != "":
		return fmt.Errorf("redirect: cannot be combined with rewrite")
	case route.Rewrite != "" && !validPath(route.Rewrite):
		return fmt.Errorf("rewrite: expected a safe absolute path")
	}
	cert := route.CertName
	if u.Scheme == "http" && cert != "" {
		return fmt.Errorf("certName: requires HTTPS")
	}
	if cert == "" {
		cert = "default"
	}
	if !ValidCertName(cert) {
		return fmt.Errorf("certName: invalid PEM alias")
	}
	host := hosts[u.Host]
	if host == nil {
		host = &hostRoutes{scheme: u.Scheme, cert: cert, paths: make(map[string]location)}
		hosts[u.Host] = host
	}
	if host.scheme != u.Scheme {
		return fmt.Errorf("url: HTTP conflicts with HTTPS on %s", u.Host)
	}
	if host.cert != cert {
		return fmt.Errorf("certName: conflicting certificates on %s", u.Host)
	}
	for _, match := range locationPaths(u.Path, route.PathType) {
		path, exact := strings.CutPrefix(match, "=")
		if _, exists := host.paths[path]; exists {
			return fmt.Errorf("url: conflicting location %s on %s", match, u.Host)
		}
		host.paths[path] = location{exact: exact, redirect: dest}
	}
	return nil
}

// matchRedirect follows nginx's exact host, longest wildcard and location precedence.
// HTTPS servers also reserve their HTTP hostname for the automatic upgrade.
func matchRedirect(hosts map[string]*hostRoutes, target *url.URL) *redirect {
	name := target.Host
	host := hosts[name]
	for host == nil || (target.Scheme == "https" && host.scheme != "https") {
		suffix := strings.IndexByte(name, '.')
		if suffix < 0 {
			return nil
		}
		name = name[suffix+1:]
		host = hosts["*."+name]
	}
	if match, ok := host.paths[target.Path]; ok {
		return match.redirect
	}
	// Generated prefix locations always end in a slash.
	for path := strings.TrimSuffix(target.Path, "/"); path != ""; {
		slash := strings.LastIndexByte(path, '/')
		if match, ok := host.paths[path[:slash+1]]; ok && !match.exact {
			return match.redirect
		}
		path = path[:slash]
	}
	return nil
}

func locationPaths(path string, kind PathType) []string {
	if kind == Exact {
		return []string{"=" + path}
	}
	path = strings.TrimRight(path, "/")
	if path == "" {
		return []string{"/"}
	}
	return []string{"=" + path, path + "/"}
}

func parseURL(value string, redirect bool) (*url.URL, error) {
	u, err := url.Parse(value)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil ||
		u.Host == "" || strings.Contains(value, "#") || u.RawPath != "" {
		return nil, fmt.Errorf("expected a safe absolute HTTP(S) URL")
	}
	u.Host = strings.ToLower(u.Host)
	host := u.Host
	if !redirect {
		host = strings.TrimPrefix(host, "*.")
	}
	if !validDNS(host, false) || net.ParseIP(host) != nil {
		return nil, fmt.Errorf("expected a DNS hostname without port")
	}
	if u.Path == "" {
		u.Path = "/"
	}
	if !validPath(u.Path) || (!redirect && (u.ForceQuery || u.RawQuery != "")) ||
		!safeQuery.MatchString(u.RawQuery) {
		return nil, fmt.Errorf("invalid path or query")
	}
	return u, nil
}

func validPath(path string) bool {
	if !safePath.MatchString(path) || strings.Contains(path, "//") {
		return false
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

func validDNS(name string, upstream bool) bool {
	if len(name) > 253 {
		return false
	}
	for label := range strings.SplitSeq(name, ".") {
		if !hostLabel.MatchString(label) && (!upstream || !identifier.MatchString(label)) {
			return false
		}
	}
	return true
}
