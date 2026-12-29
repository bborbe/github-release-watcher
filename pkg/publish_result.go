// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"sync"
	"time"

	"github.com/bborbe/cqrs/base"
	libtime "github.com/bborbe/time"
)

//counterfeiter:generate -o ../mocks/publish_result_awaiter.go --fake-name PublishResultAwaiter . PublishResultAwaiter

// PublishResultAwaiter waits for the CQRS result of a published CreateTaskCommand.
// The watcher uses it to advance the repo's cursor only once the task file
// exists (record-after-success) instead of on the Kafka send: a create-task
// that fails in the controller must be re-emitted on the next poll, not
// suppressed as sha-unchanged.
type PublishResultAwaiter interface {
	// Await blocks until a result arrives for each request id or ctx expires.
	// It returns the results that arrived, keyed by request id.
	Await(ctx context.Context, requestIDs []base.RequestID) map[base.RequestID]base.Result
}

//counterfeiter:generate -o ../mocks/result_collector.go --fake-name ResultCollector . ResultCollector

// ResultCollector buffers CQRS results from the result topic and hands them to
// Await callers. It implements base.ResultHandler so the result consumer can
// feed it directly.
//
// Results may arrive before Await is called (a fast controller answers while
// the poll cycle is still publishing the remaining repos), so Handle buffers
// them; the buffer is pruned on every Handle to keep it bounded.
type ResultCollector interface {
	PublishResultAwaiter
	base.ResultHandler
}

type resultCollector struct {
	mu      sync.Mutex
	waiters map[base.RequestID]chan base.Result
	buffers map[base.RequestID]bufferedResult
	clock   libtime.CurrentDateTimeGetter
}

type bufferedResult struct {
	result     base.Result
	receivedAt libtime.DateTime
}

// resultBufferTTL bounds how long an unclaimed result is kept. It must exceed
// the poll interval (20m on prod): a result that arrives after its own cycle
// stopped waiting is claimed at the start of the next cycle.
const resultBufferTTL = time.Hour

// NewResultCollector returns an empty ResultCollector. The clock is injected so
// tests can fix the current time (libtime go-time rule: never time.Now() in
// business logic).
func NewResultCollector(clock libtime.CurrentDateTimeGetter) ResultCollector {
	return &resultCollector{
		waiters: make(map[base.RequestID]chan base.Result),
		buffers: make(map[base.RequestID]bufferedResult),
		clock:   clock,
	}
}

// HandleResult stores the result and delivers it to a waiting Await caller, if
// any. It implements base.ResultHandler.
func (c *resultCollector) HandleResult(_ context.Context, result base.Result) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneLocked(c.clock.Now())
	if ch, ok := c.waiters[result.RequestID]; ok {
		delete(c.waiters, result.RequestID)
		select {
		case ch <- result:
		default:
		}
		return nil
	}
	c.buffers[result.RequestID] = bufferedResult{result: result, receivedAt: c.clock.Now()}
	return nil
}

// Await blocks until each request id has a result or ctx is done, returning
// the results that arrived. A result that arrived before Await was called is
// returned immediately.
func (c *resultCollector) Await(
	ctx context.Context,
	requestIDs []base.RequestID,
) map[base.RequestID]base.Result {
	got := make(map[base.RequestID]base.Result, len(requestIDs))
	chans := make(map[base.RequestID]chan base.Result, len(requestIDs))
	c.mu.Lock()
	for _, id := range requestIDs {
		if buffered, ok := c.buffers[id]; ok {
			delete(c.buffers, id)
			got[id] = buffered.result
			continue
		}
		ch := make(chan base.Result, 1)
		c.waiters[id] = ch
		chans[id] = ch
	}
	c.mu.Unlock()
	for id, ch := range chans {
		select {
		case result := <-ch:
			got[id] = result
		case <-ctx.Done():
			c.mu.Lock()
			for remaining := range chans {
				delete(c.waiters, remaining)
			}
			c.mu.Unlock()
			// Drain results already delivered into the waiter channels so a
			// success that raced the deadline is not lost.
			for remainingID, remainingCh := range chans {
				if _, ok := got[remainingID]; ok {
					continue
				}
				select {
				case result := <-remainingCh:
					got[remainingID] = result
				default:
				}
			}
			return got
		}
	}
	return got
}

// pruneLocked drops buffered results older than resultBufferTTL. The caller
// holds c.mu.
func (c *resultCollector) pruneLocked(now libtime.DateTime) {
	for id, buffered := range c.buffers {
		if now.Sub(buffered.receivedAt).Duration() > resultBufferTTL {
			delete(c.buffers, id)
		}
	}
}
