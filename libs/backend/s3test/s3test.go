package s3test

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/caredai/gstor/libs/backend"
	"github.com/caredai/gstor/libs/dockertest"
)

// Image is the RustFS image the server runs.
const Image = "rustfs/rustfs:1.0.7"

// Credentials of the server's root user.
const (
	AccessKey = "gstor-test"
	SecretKey = "gstor-test-secret"
)

// Server is a running RustFS server.
type Server struct {
	container *dockertest.Container
	// Endpoint is the S3 endpoint URL.
	Endpoint string
	client   *s3.Client
	next     atomic.Int64
}

// Start runs the server. It fails with an error wrapping
// dockertest.ErrUnavailable when Docker is unreachable.
func Start(ctx context.Context) (*Server, error) {
	engine, err := dockertest.Connect(ctx)
	if err != nil {
		return nil, err
	}
	c, err := engine.Run(ctx, dockertest.Spec{
		Image: Image,
		Name:  "s3test",
		Env:   []string{"RUSTFS_ACCESS_KEY=" + AccessKey, "RUSTFS_SECRET_KEY=" + SecretKey},
		Ports: []string{"9000/tcp"},
		Tmpfs: map[string]string{"/data": "rw,mode=1777", "/logs": "rw,mode=1777"},
	})
	if err != nil {
		return nil, fmt.Errorf("s3test: run %s: %w", Image, err)
	}
	s := &Server{container: c, Endpoint: "http://" + c.Addr("9000/tcp")}
	s.client = s3.New(s3.Options{
		Region: "us-east-1", UsePathStyle: true, BaseEndpoint: aws.String(s.Endpoint),
		Credentials: credentials.NewStaticCredentialsProvider(AccessKey, SecretKey, ""),
	})
	err = dockertest.Wait(ctx, time.Minute, func(ctx context.Context) error {
		_, err := s.client.ListBuckets(ctx, &s3.ListBucketsInput{})
		return err
	})
	if err != nil {
		logs, _ := c.Logs(context.WithoutCancel(ctx))
		return nil, errors.Join(fmt.Errorf("s3test: wait for server: %w\n%s", err, logs), c.Close(context.WithoutCancel(ctx)))
	}
	return s, nil
}

// Close stops the server.
func (s *Server) Close(ctx context.Context) error { return s.container.Close(ctx) }

// Client returns a client of the server.
func (s *Server) Client() *s3.Client { return s.client }

// Bucket creates a fresh bucket and returns the backend configuration that
// uses it. On a nil server it skips t.
func (s *Server) Bucket(t testing.TB) backend.S3Config {
	t.Helper()
	if s == nil {
		t.Skip("s3test: no RustFS server (Docker unavailable or -short)")
	}
	name := fmt.Sprintf("gstor-test-%d", s.next.Add(1))
	if _, err := s.client.CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: aws.String(name)}); err != nil {
		t.Fatalf("s3test: create bucket %s: %v", name, err)
	}
	return backend.S3Config{
		Bucket: name, Endpoint: s.Endpoint, ForcePathStyle: true,
		AccessKeyID: AccessKey, SecretAccessKey: SecretKey,
	}
}

// Main runs a test binary's tests against a server, skipping them when
// Docker is unavailable or testing.Short is set. Call it from TestMain;
// set receives the server, or nil.
func Main(m *testing.M, set func(*Server)) int {
	ctx := context.Background()
	if !flag.Parsed() {
		flag.Parse()
	}
	var srv *Server
	if !testing.Short() {
		var err error
		srv, err = Start(ctx)
		switch {
		case errors.Is(err, dockertest.ErrUnavailable):
		case err != nil:
			fmt.Println(err)
			return 1
		}
	}
	set(srv)
	code := m.Run()
	if srv != nil {
		if err := srv.Close(ctx); err != nil {
			fmt.Println(err)
			return 1
		}
	}
	return code
}
