//go:build integration

package main

// The integration tests run against this machine's Docker and kind.
func init() { integrationBuild = true }
