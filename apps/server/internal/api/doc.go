// Package api is the request layer shared by the HTTP surfaces: it gives
// every request an ID, resolves its tenant, authenticates its caller on
// demand and builds the storage services scoped to it. It also renders
// errors as the JSON body of the data plane.
package api
