// Package config loads the server settings from GSTOR_* environment
// variables and an optional YAML file (architecture §11.2). Every setting
// has one flat name: GSTOR_SERVER_PORT in the environment is server_port in
// the file. The environment wins over the file.
package config
