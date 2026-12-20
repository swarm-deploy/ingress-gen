package httproutes

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// ParseLabels decodes http.port and http.routes.<id>.<field> labels.
// Call Validate with the complete Services map to check routing conflicts.
func ParseLabels(labels map[string]string) (Service, error) {
	service := Service{Routes: make(map[string]Route)}
	for _, key := range slices.Sorted(maps.Keys(labels)) {
		value := labels[key]
		if key == "http.port" {
			port, err := strconv.Atoi(value)
			if err != nil || port < 1 || port > 65535 {
				return Service{}, fmt.Errorf("http.port: expected a port in 1–65535")
			}
			service.Port = port
			continue
		}
		suffix, ok := strings.CutPrefix(key, "http.routes.")
		if !ok {
			continue
		}
		id, field, ok := strings.Cut(suffix, ".")
		if !ok || !identifier.MatchString(id) {
			return Service{}, fmt.Errorf("label %q: expected http.routes.<id>.<field>", key)
		}
		route := service.Routes[id]
		switch field {
		case "url":
			route.URL = value
		case "pathType":
			route.PathType = PathType(value)
		case "rewrite":
			route.Rewrite = value
		case "redirect":
			route.Redirect = value
		case "certName":
			route.CertName = value
		default:
			return Service{}, fmt.Errorf("label %q: unknown route field", key)
		}
		service.Routes[id] = route
	}
	return service, nil
}
