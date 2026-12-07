// Package jobworkerv1 holds the JobWorker gRPC API, jobworker.proto, and the Go code
// generated from it.
package jobworkerv1

// Generated with protoc v7.36.2 (libprotoc 36.2) and the plugins at the versions below.
// go install puts the plugins in GOBIN, which must come first in PATH so that protoc
// finds these versions.
//
//go:generate go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.12
//go:generate go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.6.2
//go:generate protoc --go_out=. --go_opt=paths=source_relative --go-grpc_out=. --go-grpc_opt=paths=source_relative jobworker.proto
