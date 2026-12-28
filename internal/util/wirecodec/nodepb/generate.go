// Package nodepb defines typed Protobuf wire contracts for negotiated
// Master-Node HTTP serialization.
package nodepb

//go:generate protoc --go_out=. --go_opt=paths=source_relative node_wire.proto
