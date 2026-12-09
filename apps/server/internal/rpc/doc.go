// Package rpc implements the Connect services of the management and admin
// APIs (architecture §4.1). Handlers read the request state that
// api.Middleware attaches, call the storage services and convert between
// Protobuf messages and core types.
package rpc
