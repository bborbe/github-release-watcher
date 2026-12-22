// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// FilterSkipMessage re-exports the private filterSkipMessage for the external
// test package. The _test.go suffix keeps this file out of production builds.
var FilterSkipMessage = filterSkipMessage

var (
	CountReleasable      = countReleasable
	HasUnreleasedHeading = hasUnreleasedHeading
	HighestSemverTag     = highestSemverTag
	RangeEmittedMessage  = rangeEmittedMessage
	RangeFaultMessage    = rangeFaultMessage
)

var _ = func(repoKey, reason string) string {
	return filterSkipMessage(repoKey, reason)
}
