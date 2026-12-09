// Package app wires the server from its configuration: the backend, the
// tenancy (single tenant or the control database), the HTTP surfaces, the
// job queue and the outbox relay. It is the only package that knows every
// other one.
package app
