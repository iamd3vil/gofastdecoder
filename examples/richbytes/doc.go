// Package richbytes exercises fastgen's -string-bytes option on examples/rich/rich.xml,
// emitting ASCII/Unicode string fields as reusable []byte slices for zero-allocation decoding.
package richbytes

//go:generate go run ../../fastgen -in ../rich/rich.xml -out rich_gen.go -pkg richbytes -string-bytes
