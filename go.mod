module github.com/swarm-deploy/ingress-gen

go 1.27.5

require (
	github.com/DrSmithFr/go-console v1.4.4
	github.com/stretchr/testify v1.12.1
	github.com/swarm-deploy/dockertester v0.2.0
	github.com/swarm-deploy/downward-otel/go v0.1.0
	go.opentelemetry.io/otel v1.47.0
	go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc v1.46.0
	go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp v1.46.0
	go.opentelemetry.io/otel/sdk v1.47.0
	go.opentelemetry.io/otel/trace v1.47.0
	go.yaml.in/yaml/v3 v3.0.5
)
