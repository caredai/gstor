// Package coretest provides in-memory implementations of the core
// interfaces for tests: Store, a metadata store whose row-level security is
// a Go function, and Backend, an object store in a map.
//
// They follow the contracts of core.Store, core.Tx and core.Backend closely
// enough for service tests, but they are not databases: transactions are
// serialized, and the listing supports name order only.
package coretest
