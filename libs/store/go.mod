module github.com/caredai/gstor/libs/store

go 1.27.1

require (
	github.com/caredai/gstor/libs/core v0.0.0
	github.com/caredai/gstor/libs/dockertest v0.0.0
	github.com/caredai/gstor/libs/lifecycle v0.0.0
	github.com/caredai/gstor/libs/listing v0.0.0
	github.com/caredai/gstor/libs/token v0.0.0
	github.com/caredai/gstor/libs/vector v0.0.0
	github.com/jackc/pgx/v5 v5.13.0
)

require (
	github.com/caredai/gstor/libs/delivery v0.0.0 // indirect
	github.com/caredai/gstor/libs/media v0.0.0 // indirect
	github.com/caredai/gstor/libs/naming v0.0.0 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.3 // indirect
	golang.org/x/sync v0.22.0 // indirect
	golang.org/x/text v0.41.0 // indirect
)

replace github.com/caredai/gstor/libs/core => ../core

replace github.com/caredai/gstor/libs/lifecycle => ../lifecycle

replace github.com/caredai/gstor/libs/listing => ../listing

replace github.com/caredai/gstor/libs/naming => ../naming

replace github.com/caredai/gstor/libs/media => ../media

replace github.com/caredai/gstor/libs/delivery => ../delivery

replace github.com/caredai/gstor/libs/dockertest => ../dockertest

replace github.com/caredai/gstor/libs/token => ../token

replace github.com/caredai/gstor/libs/vector => ../vector
