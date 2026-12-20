package tracing

import "go.opentelemetry.io/otel/attribute"

const (
	ConfigBytes      = attribute.Key("ingress.input.config_bytes")
	CertCount        = attribute.Key("ingress.input.pem_count")
	Stage            = attribute.Key("ingress.stage")
	CertAlias        = attribute.Key("ingress.certificate.alias")
	CertValid        = attribute.Key("ingress.certificate.valid")
	CertNotAfter     = attribute.Key("ingress.certificate.not_after")
	Attempts         = attribute.Key("ingress.attempts")
	Attempt          = attribute.Key("ingress.attempt")
	WaitMilliseconds = attribute.Key("ingress.wait_ms")
	Reason           = attribute.Key("ingress.reason")
	Revision         = attribute.Key("ingress.revision")
	PreviousRevision = attribute.Key("ingress.previous_revision")
	FileCount        = attribute.Key("ingress.revision.file_count")
	Restored         = attribute.Key("ingress.revision.restored")
	BuildTime        = attribute.Key("service.build_time")
)
