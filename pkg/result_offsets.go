// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	lib "github.com/bborbe/agent"
	"github.com/bborbe/cqrs/base"
	"github.com/bborbe/errors"
	libkafka "github.com/bborbe/kafka"
	libkv "github.com/bborbe/kv"
	"github.com/golang/glog"
)

// SeedResultConsumerOffsets positions the result consumer at the current tail
// of the task result topic by storing each partition's current high-water mark
// as its next offset. Run-once mode creates a fresh in-memory offset store on
// every run, so without this the consumer starts at OffsetOldest and reads the
// entire result topic backlog before reaching the result of the command the
// run publishes. Call it before the poll publishes any command: every result
// for a command published after the snapshot has an offset at or above the
// stored mark and is consumed, so no result of the run is skipped.
func SeedResultConsumerOffsets(
	ctx context.Context,
	saramaClientProvider libkafka.SaramaClientProvider,
	db libkv.DB,
	topicPrefix base.TopicPrefix,
) error {
	saramaClient, err := saramaClientProvider.Client(ctx)
	if err != nil {
		return errors.Wrap(ctx, err, "get sarama client")
	}
	topic := lib.TaskV1SchemaID.ResultTopic(topicPrefix)
	highWaterMarks, err := libkafka.HighWaterMarks(ctx, saramaClient, topic)
	if err != nil {
		return errors.Wrapf(ctx, err, "get highwater marks for topic %s", topic)
	}
	offsetStore := libkafka.NewOffsetStore(db)
	for partition, offset := range highWaterMarks {
		select {
		case <-ctx.Done():
			return errors.Wrap(ctx, ctx.Err(), "seed result consumer offsets cancelled")
		default:
		}
		if err := offsetStore.Set(ctx, topic, partition, offset); err != nil {
			return errors.Wrapf(
				ctx,
				err,
				"set result offset for topic %s partition %d",
				topic,
				partition,
			)
		}
	}
	glog.V(2).Infof(
		"seeded result consumer offsets topic=%s highwaterMarks=%v",
		topic,
		highWaterMarks,
	)
	return nil
}
