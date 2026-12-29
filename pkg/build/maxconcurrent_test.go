// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package build_test

import (
	"github.com/bborbe/github-release-watcher/pkg/build"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("ParseMaxConcurrent", func() {
	It("keeps the default of 3 when unset (empty)", func() {
		Expect(build.ParseMaxConcurrent("")).To(Equal(3))
	})
	It("returns the parsed value when set", func() {
		Expect(build.ParseMaxConcurrent("1")).To(Equal(1))
	})
	It("returns the parsed value for 3", func() {
		Expect(build.ParseMaxConcurrent("3")).To(Equal(3))
	})
	It("keeps the default of 3 when invalid (non-numeric)", func() {
		Expect(build.ParseMaxConcurrent("abc")).To(Equal(3))
	})
	It("keeps the default of 3 when invalid (zero)", func() {
		Expect(build.ParseMaxConcurrent("0")).To(Equal(3))
	})
	It("keeps the default of 3 when invalid (negative)", func() {
		Expect(build.ParseMaxConcurrent("-2")).To(Equal(3))
	})
	It("trims surrounding whitespace", func() {
		Expect(build.ParseMaxConcurrent(" 2 ")).To(Equal(2))
	})
})
