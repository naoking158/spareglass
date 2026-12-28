//go:build !windows

package main

func claimInstance(bool) (release func(), err error) { return func() {}, nil }
