// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"time"

	"github.com/bborbe/cqrs/base"
	"github.com/bborbe/github-release-watcher/pkg"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("pkg.ResultCollector", func() {
	It("delivers a result that arrived before Await from the buffer", func() {
		collector := pkg.NewResultCollector(libtime.NewCurrentDateTime())
		Expect(collector.HandleResult(context.Background(), base.Result{
			RequestID: "req-buffered",
			Success:   true,
		})).To(Succeed())

		results := collector.Await(context.Background(), []base.RequestID{"req-buffered"})

		Expect(results).To(HaveKey(base.RequestID("req-buffered")))
		Expect(results["req-buffered"].Success).To(BeTrue())
	})

	It("delivers a result that arrives while Await is waiting", func() {
		collector := pkg.NewResultCollector(libtime.NewCurrentDateTime())
		go func() {
			time.Sleep(10 * time.Millisecond)
			_ = collector.HandleResult(context.Background(), base.Result{
				RequestID: "req-live",
				Success:   true,
			})
		}()

		results := collector.Await(context.Background(), []base.RequestID{"req-live"})

		Expect(results).To(HaveKey(base.RequestID("req-live")))
		Expect(results["req-live"].Success).To(BeTrue())
	})

	It("returns the results that arrived when the context expires", func() {
		collector := pkg.NewResultCollector(libtime.NewCurrentDateTime())
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()

		results := collector.Await(ctx, []base.RequestID{"req-missing"})

		Expect(results).To(BeEmpty())
	})
})
