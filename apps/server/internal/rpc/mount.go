package rpc

import (
	"fmt"
	"net/http"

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
			return c
		}),
		vanguard.WithMaxReadBytes(MaxMessageBytes),
	); err != nil {
		return fmt.Errorf("rpc: rest: %w", err)
	}
	mux.Handle(restPrefix, rest)
	return nil
}
