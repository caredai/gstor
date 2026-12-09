module github.com/caredai/gstor/libs/storage

go 1.27.1

require (
	github.com/caredai/gstor/libs/core v0.0.0
	github.com/caredai/gstor/libs/delivery v0.0.0
	github.com/caredai/gstor/libs/lifecycle v0.0.0
	github.com/caredai/gstor/libs/listing v0.0.0
	github.com/caredai/gstor/libs/media v0.0.0
	github.com/caredai/gstor/libs/naming v0.0.0
	github.com/caredai/gstor/libs/token v0.0.0
	github.com/caredai/gstor/libs/vector v0.0.0
)

replace github.com/caredai/gstor/libs/core => ../core

replace github.com/caredai/gstor/libs/naming => ../naming

replace github.com/caredai/gstor/libs/media => ../media

replace github.com/caredai/gstor/libs/lifecycle => ../lifecycle

replace github.com/caredai/gstor/libs/listing => ../listing

replace github.com/caredai/gstor/libs/delivery => ../delivery

replace github.com/caredai/gstor/libs/token => ../token

replace github.com/caredai/gstor/libs/vector => ../vector
