// Package pgtest runs a PostgreSQL container for integration tests and
// hands out migrated databases cloned from a template.
//
// Run the server once per test binary from TestMain with Main, which
// leaves the server nil when Docker is unreachable or -short is set; a nil
// server's Database skips the test:
//
//	var srv *pgtest.Server
//
//	func TestMain(m *testing.M) {
//		os.Exit(pgtest.Main(m, func(s *pgtest.Server) { srv = s }))
//	}
package pgtest
