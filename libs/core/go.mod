module github.com/caredai/gstor/libs/core

go 1.27.1

require (
	github.com/caredai/gstor/libs/delivery v0.0.0
	github.com/caredai/gstor/libs/lifecycle v0.0.0
	github.com/caredai/gstor/libs/listing v0.0.0
	github.com/caredai/gstor/libs/naming v0.0.0
	github.com/caredai/gstor/libs/vector v0.0.0
)

require github.com/caredai/gstor/libs/media v0.0.0 // indirect

replace github.com/caredai/gstor/libs/lifecycle => ../lifecycle

replace github.com/caredai/gstor/libs/listing => ../listing

replace github.com/caredai/gstor/libs/delivery => ../delivery

replace github.com/caredai/gstor/libs/naming => ../naming

replace github.com/caredai/gstor/libs/media => ../media

replace github.com/caredai/gstor/libs/vector => ../vector
