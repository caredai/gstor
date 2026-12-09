module github.com/caredai/gstor/libs/jobs

go 1.27.1

require (
	github.com/caredai/gstor/libs/core v0.0.0
	github.com/caredai/gstor/libs/naming v0.0.0
	github.com/caredai/gstor/libs/store v0.0.0
	github.com/jackc/pgx/v5 v5.13.0
	github.com/riverqueue/river v0.51.2
	github.com/riverqueue/river/riverdriver/riverpgxv5 v0.51.2
	github.com/riverqueue/river/rivertype v0.51.2
)

require (
	github.com/caredai/gstor/libs/delivery v0.0.0 // indirect
	github.com/caredai/gstor/libs/dockertest v0.0.0 // indirect
	github.com/caredai/gstor/libs/lifecycle v0.0.0 // indirect
	github.com/caredai/gstor/libs/listing v0.0.0 // indirect
	github.com/caredai/gstor/libs/media v0.0.0 // indirect
	github.com/caredai/gstor/libs/vector v0.0.0 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.3 // indirect
	github.com/riverqueue/river/riverdriver v0.51.2 // indirect
	github.com/riverqueue/river/rivershared v0.51.2 // indirect
	github.com/tidwall/gjson v1.20.0 // indirect
	github.com/tidwall/match v1.2.0 // indirect
	github.com/tidwall/pretty v1.2.1 // indirect
	github.com/tidwall/sjson v1.2.5 // indirect
	golang.org/x/sync v0.24.0 // indirect
	golang.org/x/text v0.43.0 // indirect
)

replace github.com/caredai/gstor/libs/core => ../core

replace github.com/caredai/gstor/libs/naming => ../naming

replace github.com/caredai/gstor/libs/delivery => ../delivery

replace github.com/caredai/gstor/libs/media => ../media

replace github.com/caredai/gstor/libs/lifecycle => ../lifecycle

replace github.com/caredai/gstor/libs/listing => ../listing

replace github.com/caredai/gstor/libs/dockertest => ../dockertest

replace github.com/caredai/gstor/libs/store => ../store

replace github.com/caredai/gstor/libs/vector => ../vector
