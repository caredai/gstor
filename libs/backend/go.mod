module github.com/caredai/gstor/libs/backend

go 1.27.1

require (
	github.com/aws/aws-sdk-go-v2 v1.49.1
	github.com/aws/aws-sdk-go-v2/credentials v1.21.10
	github.com/aws/aws-sdk-go-v2/service/s3 v1.118.0
	github.com/aws/smithy-go v1.29.0
	github.com/caredai/gstor/libs/core v0.0.0
	github.com/caredai/gstor/libs/delivery v0.0.0
	github.com/caredai/gstor/libs/dockertest v0.0.0
	github.com/caredai/gstor/libs/naming v0.0.0
	github.com/caredai/gstor/libs/vector v0.0.0
	golang.org/x/sys v0.50.0
)

require (
	github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream v1.7.30 // indirect
	github.com/aws/aws-sdk-go-v2/internal/configsources v1.5.16 // indirect
	github.com/aws/aws-sdk-go-v2/internal/endpoints/v2 v2.8.16 // indirect
	github.com/aws/aws-sdk-go-v2/internal/v4a v1.5.16 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/accept-encoding v1.13.28 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/checksum v1.11.17 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/presigned-url v1.14.16 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/s3shared v1.20.16 // indirect
	github.com/caredai/gstor/libs/lifecycle v0.0.0 // indirect
	github.com/caredai/gstor/libs/listing v0.0.0 // indirect
	github.com/caredai/gstor/libs/media v0.0.0 // indirect
)

replace github.com/caredai/gstor/libs/core => ../core

replace github.com/caredai/gstor/libs/naming => ../naming

replace github.com/caredai/gstor/libs/delivery => ../delivery

replace github.com/caredai/gstor/libs/media => ../media

replace github.com/caredai/gstor/libs/lifecycle => ../lifecycle

replace github.com/caredai/gstor/libs/listing => ../listing

replace github.com/caredai/gstor/libs/dockertest => ../dockertest

replace github.com/caredai/gstor/libs/vector => ../vector
