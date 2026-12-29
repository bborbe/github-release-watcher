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

	It("returns the partial results for multiple request ids", func() {
		collector := pkg.NewResultCollector(libtime.NewCurrentDateTime())
		Expect(collector.HandleResult(context.Background(), base.Result{
			RequestID: "req-a",
			Success:   true,
		})).To(Succeed())

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		results := collector.Await(ctx, []base.RequestID{"req-a", "req-b"})

		Expect(results).To(HaveKey(base.RequestID("req-a")))
		Expect(results).NotTo(HaveKey(base.RequestID("req-b")))
	})

	It("returns a result delivered into a waiter channel before the context expires", func() {
		collector := pkg.NewResultCollector(libtime.NewCurrentDateTime())
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan map[base.RequestID]base.Result, 1)
		go func() {
			done <- collector.Await(ctx, []base.RequestID{"req-race", "req-late"})
		}()
		time.Sleep(10 * time.Millisecond)
		Expect(collector.HandleResult(context.Background(), base.Result{
			RequestID: "req-race",
			Success:   true,
		})).To(Succeed())
		cancel()

		results := <-done

		Expect(results).To(HaveKey(base.RequestID("req-race")))
		Expect(results["req-race"].Success).To(BeTrue())
	})

	It("buffers a result that arrives after the Await context expired", func() {
		collector := pkg.NewResultCollector(libtime.NewCurrentDateTime())
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()
		Expect(collector.Await(ctx, []base.RequestID{"req-late"})).To(BeEmpty())

		Expect(collector.HandleResult(context.Background(), base.Result{
			RequestID: "req-late",
			Success:   true,
		})).To(Succeed())

		results := collector.Await(context.Background(), []base.RequestID{"req-late"})
		Expect(results).To(HaveKey(base.RequestID("req-late")))
		Expect(results["req-late"].Success).To(BeTrue())
	})

	It("prunes buffered results older than the buffer TTL", func() {
		now := libtime.NewDateTime(2026, time.December, 29, 12, 0, 0, 0, time.UTC)
		clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime { return now })
		collector := pkg.NewResultCollector(clock)
		Expect(collector.HandleResult(context.Background(), base.Result{
			RequestID: "req-old",
			Success:   true,
		})).To(Succeed())
		now = libtime.NewDateTime(2026, time.December, 29, 12, 11, 0, 0, time.UTC)
		Expect(collector.HandleResult(context.Background(), base.Result{
			RequestID: "req-new",
			Success:   true,
		})).To(Succeed())

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		results := collector.Await(ctx, []base.RequestID{"req-old", "req-new"})

		Expect(results).NotTo(HaveKey(base.RequestID("req-old")))
		Expect(results).To(HaveKey(base.RequestID("req-new")))
	})
})
