package rpc

import (
	"fmt"
	"io"
	"net/http"
	"strings"

	"buf.build/go/protovalidate"
	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/connect/v2/connectproto"
	"connectrpc.com/vanguard"
)

// MaxMessageBytes bounds a request message.
const MaxMessageBytes = 4 << 20

// NewServer returns a Connect server with the recover, error and
// validation interceptors, then extra, innermost last.
func NewServer(extra ...connect.ServerInterceptor) (*connect.Server, error) {
	v, err := protovalidate.New()
	if err != nil {
		return nil, fmt.Errorf("rpc: validator: %w", err)
	}
	return connect.NewServer(append([]connect.ServerInterceptor{Recover(), Errors(), Validate(v)}, extra...)...), nil
}

// Mount serves server on mux: Connect at its procedure paths and the REST
// transcoding of the google.api.http annotations under restPrefix. JSON
// uses the proto field names.
func Mount(mux *http.ServeMux, server *connect.Server, restPrefix string) error {
	json := connectproto.NewJSONCodec()
	json.MarshalOptions.UseProtoNames = true
	connecthttp.Mount(mux, server,
		connecthttp.WithCodecs(connectproto.NewBinaryCodec(), json),
		connecthttp.WithReadMaxBytes(MaxMessageBytes),
	)
	rest := http.NewServeMux()
	if err := vanguard.Mount(rest, server,
		vanguard.WithCodec(func(res connectproto.TypeResolver) vanguard.RESTCodec {
			c := vanguard.NewJSONCodec(res)
			c.MarshalOptions.UseProtoNames = true
			// A REST body is written by hand: a field gstor does not know,
			// such as an unsupported lifecycle action, is an error rather
			// than silently dropped.
			c.UnmarshalOptions.DiscardUnknown = false
			return c
		}),
		vanguard.WithMaxReadBytes(MaxMessageBytes),
	); err != nil {
		return fmt.Errorf("rpc: rest: %w", err)
	}
	mux.Handle(restPrefix, emptyBody(rest))
	return nil
}

// emptyBody serves a POST with an empty body as one with an empty JSON
// object, so that a call whose fields are all in its path or query, such
// as emptying a bucket, needs no body. PUT and PATCH bodies are the values
// written, so an empty one stays an error instead of writing zero values.
func emptyBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.ContentLength == 0 {
			r = r.Clone(r.Context())
			r.Body = io.NopCloser(strings.NewReader("{}"))
			r.ContentLength = 2
			if r.Header.Get("Content-Type") == "" {
				r.Header.Set("Content-Type", "application/json")
			}
		}
		next.ServeHTTP(w, r)
	})
}
