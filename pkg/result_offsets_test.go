// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	stderrors "errors"

	lib "github.com/bborbe/agent"
	"github.com/bborbe/cqrs/base"
	"github.com/bborbe/github-release-watcher/pkg"
	libkafka "github.com/bborbe/kafka"
	libkafkamocks "github.com/bborbe/kafka/mocks"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("pkg.SeedResultConsumerOffsets", func() {
	var (
		ctx          context.Context
		provider     *libkafkamocks.KafkaSaramaClientProvider
		saramaClient *libkafkamocks.KafkaSaramaClient
		topicPrefix  base.TopicPrefix
		topic        libkafka.Topic
	)

	BeforeEach(func() {
		ctx = context.Background()
		topicPrefix = base.TopicPrefix("develop")
		topic = lib.TaskV1SchemaID.ResultTopic(topicPrefix)
		saramaClient = new(libkafkamocks.KafkaSaramaClient)
		provider = new(libkafkamocks.KafkaSaramaClientProvider)
		provider.ClientReturns(saramaClient, nil)
	})

	It("stores each partition's high-water mark as the result consumer's next offset", func() {
		saramaClient.PartitionsReturns([]int32{0, 1}, nil)
		saramaClient.GetOffsetCalls(func(
			topicName string,
			partition int32,
			offset int64,
		) (int64, error) {
			Expect(topicName).To(Equal(topic.String()))
			Expect(offset).To(Equal(int64(libkafka.OffsetNewest)))
			if partition == 0 {
				return 1112663, nil
			}
			return 42, nil
		})

		db := pkg.NewMemDB()
		Expect(pkg.SeedResultConsumerOffsets(ctx, provider, db, topicPrefix)).To(Succeed())

		store := libkafka.NewOffsetStore(db)
		offset0, err := store.Get(ctx, topic, 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(offset0).To(Equal(libkafka.Offset(1112663)))
		offset1, err := store.Get(ctx, topic, 1)
		Expect(err).NotTo(HaveOccurred())
		Expect(offset1).To(Equal(libkafka.Offset(42)))
	})

	It("makes the consumer's offset manager start at the snapshot instead of OffsetOldest", func() {
		// The consumer reads its start offset through NextOffset. Without the
		// seeding (the pre-fix configuration) the fresh in-memory store holds
		// nothing, so NextOffset returns OffsetOldest (-2) and the consumer
		// replays the ~1.1M-message backlog before the result published after
		// the snapshot is reached. With the seeding it starts at the snapshot.
		saramaClient.PartitionsReturns([]int32{0}, nil)
		saramaClient.GetOffsetReturns(1112663, nil)

		db := pkg.NewMemDB()
		Expect(pkg.SeedResultConsumerOffsets(ctx, provider, db, topicPrefix)).To(Succeed())

		offsetManager := libkafka.NewStoreOffsetManager(
			libkafka.NewOffsetStore(db),
			libkafka.OffsetOldest,
			libkafka.OffsetNewest,
		)
		nextOffset, err := offsetManager.NextOffset(ctx, topic, 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(nextOffset).To(Equal(libkafka.Offset(1112663)))
	})

	It("returns an error when the sarama client cannot be created", func() {
		provider.ClientReturns(nil, stderrors.New("broker unreachable"))

		err := pkg.SeedResultConsumerOffsets(ctx, provider, pkg.NewMemDB(), topicPrefix)

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("get sarama client"))
	})

	It("returns an error when the high-water marks cannot be read", func() {
		saramaClient.PartitionsReturns(nil, stderrors.New("metadata unavailable"))

		err := pkg.SeedResultConsumerOffsets(ctx, provider, pkg.NewMemDB(), topicPrefix)

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("highwater marks"))
	})
})
