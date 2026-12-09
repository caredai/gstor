// Package s3test runs a RustFS container for integration tests and hands
// out fresh buckets on it.
//
// Run the server once per test binary from TestMain with Main, which
// leaves the server nil when Docker is unreachable or -short is set; a nil
// server's Bucket skips the test:
//
//	var srv *s3test.Server
//
//	func TestMain(m *testing.M) {
//		os.Exit(s3test.Main(m, func(s *s3test.Server) { srv = s }))
//	}
package s3test
