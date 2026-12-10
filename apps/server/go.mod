module github.com/caredai/gstor/apps/server

go 1.27.1

require (
	buf.build/go/protovalidate v1.4.0
	connectrpc.com/connect/v2 v2.0.2
	connectrpc.com/vanguard v0.5.0
	github.com/aws/aws-sdk-go-v2 v1.49.1
	github.com/aws/aws-sdk-go-v2/credentials v1.21.10
	github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager v0.6.5
	github.com/aws/aws-sdk-go-v2/service/s3 v1.118.0
	github.com/aws/smithy-go v1.29.0
	github.com/caredai/gstor/libs/backend v0.0.0
	github.com/caredai/gstor/libs/core v0.0.0
	github.com/caredai/gstor/libs/delivery v0.0.0
	github.com/caredai/gstor/libs/jobs v0.0.0
	github.com/caredai/gstor/libs/lifecycle v0.0.0
	github.com/caredai/gstor/libs/listing v0.0.0
	github.com/caredai/gstor/libs/media v0.0.0
	github.com/caredai/gstor/libs/naming v0.0.0
	github.com/caredai/gstor/libs/proto v0.0.0
	github.com/caredai/gstor/libs/s3xml v0.0.0-00010101000000-000000000000
	github.com/caredai/gstor/libs/sigv4 v0.0.0-00010101000000-000000000000
	github.com/caredai/gstor/libs/storage v0.0.0
	github.com/caredai/gstor/libs/store v0.0.0
	github.com/caredai/gstor/libs/token v0.0.0
	github.com/caredai/gstor/libs/transform v0.0.0
	github.com/caredai/gstor/libs/tusproto v0.0.0
	github.com/caredai/gstor/libs/vector v0.0.0
	github.com/caredai/gstor/libs/webhooks v0.0.0
	github.com/exaring/otelpgx v0.14.0
	github.com/go-viper/mapstructure/v2 v2.5.0
	github.com/jackc/pgx/v5 v5.13.0
	github.com/knadh/koanf/parsers/yaml v1.1.1
	github.com/knadh/koanf/providers/env/v2 v2.0.2
	github.com/knadh/koanf/providers/file v1.2.1
	github.com/knadh/koanf/v2 v2.4.1
	github.com/prometheus/client_golang v1.25.0
	github.com/riverqueue/river/rivertype v0.51.2
	github.com/riverqueue/rivercontrib/otelriver v0.12.0
	go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp v0.73.0
	go.opentelemetry.io/otel v1.48.0
	go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp v1.48.0
	go.opentelemetry.io/otel/exporters/prometheus v0.70.0
	go.opentelemetry.io/otel/metric v1.48.0
	go.opentelemetry.io/otel/sdk v1.48.0
	go.opentelemetry.io/otel/sdk/metric v1.48.0
	go.opentelemetry.io/otel/trace v1.48.0
	google.golang.org/genproto/googleapis/rpc v0.0.0-20261208174415-ec42e8b014cb
	google.golang.org/protobuf v1.36.12
)

require (
	buf.build/gen/go/bufbuild/protovalidate/protocolbuffers/go v1.36.12-20260825204119-511051f7f437.2 // indirect
	cel.dev/cel-go v0.32.0 // indirect
	cel.dev/expr v0.25.3 // indirect
	github.com/antlr4-go/antlr/v4 v4.13.1 // indirect
	github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream v1.7.30 // indirect
	github.com/aws/aws-sdk-go-v2/internal/configsources v1.5.16 // indirect
	github.com/aws/aws-sdk-go-v2/internal/endpoints/v2 v2.8.16 // indirect
	github.com/aws/aws-sdk-go-v2/internal/v4a v1.5.16 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/accept-encoding v1.13.28 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/checksum v1.11.17 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/presigned-url v1.14.16 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/s3shared v1.20.16 // indirect
	github.com/beorn7/perks v1.0.1 // indirect
	github.com/caredai/gstor/libs/dockertest v0.0.0 // indirect
	github.com/cenkalti/backoff/v7 v7.0.3 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/felixge/httpsnoop v1.1.0 // indirect
	github.com/fsnotify/fsnotify v1.9.0 // indirect
	github.com/go-logr/logr v1.4.4 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/grpc-ecosystem/grpc-gateway/v2 v2.34.0 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.3 // indirect
	github.com/knadh/koanf/maps v0.1.2 // indirect
	github.com/mitchellh/copystructure v1.2.0 // indirect
	github.com/mitchellh/reflectwalk v1.0.2 // indirect
	github.com/munnerz/goautoneg v0.0.0-20191010083416-a7dc8b61c822 // indirect
	github.com/pandatix/go-abnf v0.5.5 // indirect
	github.com/prometheus/client_model v0.6.3 // indirect
	github.com/prometheus/common v0.74.0 // indirect
	github.com/prometheus/otlptranslator v1.0.0 // indirect
	github.com/prometheus/procfs v0.23.0 // indirect
	github.com/riverqueue/river v0.51.2 // indirect
	github.com/riverqueue/river/riverdriver v0.51.2 // indirect
	github.com/riverqueue/river/riverdriver/riverpgxv5 v0.51.2 // indirect
	github.com/riverqueue/river/rivershared v0.51.2 // indirect
	github.com/tidwall/gjson v1.20.0 // indirect
	github.com/tidwall/match v1.2.0 // indirect
	github.com/tidwall/pretty v1.2.1 // indirect
	github.com/tidwall/sjson v1.2.5 // indirect
	go.opentelemetry.io/auto/sdk v1.2.2 // indirect
	go.opentelemetry.io/otel/exporters/otlp/otlptrace v1.48.0 // indirect
	go.opentelemetry.io/otel/log v1.48.0 // indirect
	go.opentelemetry.io/proto/otlp v1.11.0 // indirect
	go.yaml.in/yaml/v3 v3.0.6 // indirect
	golang.org/x/exp v0.0.0-20261113113407-e3970619a1a4 // indirect
	golang.org/x/net v0.63.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	google.golang.org/genproto/googleapis/api v0.0.0-20261202194610-22e8acf14972 // indirect
	google.golang.org/grpc v1.85.0 // indirect
)

replace github.com/caredai/gstor/libs/core => ../../libs/core

replace github.com/caredai/gstor/libs/naming => ../../libs/naming

replace github.com/caredai/gstor/libs/delivery => ../../libs/delivery

replace github.com/caredai/gstor/libs/media => ../../libs/media

replace github.com/caredai/gstor/libs/lifecycle => ../../libs/lifecycle

replace github.com/caredai/gstor/libs/listing => ../../libs/listing

replace github.com/caredai/gstor/libs/store => ../../libs/store

replace github.com/caredai/gstor/libs/token => ../../libs/token

replace github.com/caredai/gstor/libs/storage => ../../libs/storage

replace github.com/caredai/gstor/libs/backend => ../../libs/backend

replace github.com/caredai/gstor/libs/jobs => ../../libs/jobs

replace github.com/caredai/gstor/libs/webhooks => ../../libs/webhooks

replace github.com/caredai/gstor/libs/proto => ../../libs/proto

replace github.com/caredai/gstor/libs/transform => ../../libs/transform

replace github.com/caredai/gstor/libs/tusproto => ../../libs/tusproto

replace github.com/caredai/gstor/libs/s3xml => ../../libs/s3xml

replace github.com/caredai/gstor/libs/sigv4 => ../../libs/sigv4

replace github.com/caredai/gstor/libs/dockertest => ../../libs/dockertest

replace github.com/caredai/gstor/libs/vector => ../../libs/vector
