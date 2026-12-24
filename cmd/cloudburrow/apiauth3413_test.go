package main

import "github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"

// Every service API call needs a credential the instance issued (#3413).
// The package's tests start listeners without `up`'s credentials, so the
// instance's own callers present apiauthtest's token, which the check
// accepts as well.
func init() { ownerTokens.fallback = apiauthtest.Token }
