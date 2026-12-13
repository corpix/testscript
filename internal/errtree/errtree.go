// Copyright 2022 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package errtree inspects the leaves of wrapped and joined errors.
package errtree

// AllLeaves reports whether every leaf of err's unwrap tree matches.
// A nil error has no leaves.
func AllLeaves(err error, want func(error) bool) bool {
	if err == nil {
		return true
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, member := range joined.Unwrap() {
			if !AllLeaves(member, want) {
				return false
			}
		}
		return true
	}
	if u, ok := err.(interface{ Unwrap() error }); ok {
		return AllLeaves(u.Unwrap(), want)
	}
	return want(err)
}
