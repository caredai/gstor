// Package telemetry sets up the server's OpenTelemetry providers: metrics
// exported for Prometheus on the admin port, and traces exported over
// OTLP when an endpoint is configured. It is the only package that imports
// the OpenTelemetry SDK; everything else takes the providers it returns.
package telemetry
