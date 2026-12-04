//go:build !unix

package main

func lockSessionFile(string) (func(), error) {
	return func() {}, nil
}
