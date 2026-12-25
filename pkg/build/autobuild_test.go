// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package build_test

import (
	"context"
	stderrors "errors"

	"github.com/bborbe/github-release-watcher/pkg/build"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("ParseBuildConfig", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	DescribeTable("reads the dockerBuild.autoBuild opt-in",
		func(raw string, expected bool) {
			cfg, err := build.ParseBuildConfig(ctx, []byte(raw), "bborbe/example")
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.AutoBuild).To(Equal(expected))
		},
		Entry("opted in", "dockerBuild:\n  autoBuild: true\n", true),
		Entry("explicitly off", "dockerBuild:\n  autoBuild: false\n", false),
		Entry("block absent — the common case", "release:\n  autoRelease: true\n", false),
		Entry("empty file", "", false),
	)

	It("returns an error for malformed YAML rather than reading it as 'off'", func() {
		// A typo in the opt-in must be visible; silently treating it as "not
		// opted in" is how a repo ends up never building with no explanation.
		_, err := build.ParseBuildConfig(ctx, []byte("dockerBuild: [not a map"), "bborbe/example")
		Expect(err).To(HaveOccurred())
	})

	It("carries the whole dockerBuild block, not just the opt-in", func() {
		// Every template token the repo can vary comes from here, so a field
		// dropped in parsing becomes a literal placeholder in a real Job.
		cfg, err := build.ParseBuildConfig(ctx, []byte(`
dockerBuild:
  autoBuild: true
  destinations:
    - dockerhub
  pushSecret: registry-secret
  deadlineSeconds: 900
  dockerfile: Containerfile
  servicePath: bborbe/example/sub
  contextPath: /src/sub
  dockerfilePath: /src/sub
`), "bborbe/example")
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.AutoBuild).To(BeTrue())
		Expect(cfg.Destinations).To(Equal([]string{"dockerhub"}))
		Expect(cfg.PushSecret).To(Equal("registry-secret"))
		Expect(cfg.DeadlineSeconds).To(Equal(900))
		Expect(cfg.Dockerfile).To(Equal("Containerfile"))
		Expect(cfg.ServicePath).To(Equal("bborbe/example/sub"))
		Expect(cfg.ContextPath).To(Equal("/src/sub"))
		Expect(cfg.DockerfilePath).To(Equal("/src/sub"))
	})

	It("defaults servicePath to the owner-qualified repo key", func() {
		// The template defaults __SERVICE_PATH__ to the image basename, which
		// makes two repos sharing a basename indistinguishable. The dispatcher
		// must never let that default through.
		cfg, err := build.ParseBuildConfig(
			ctx, []byte("dockerBuild:\n  autoBuild: true\n"), "bborbe/example",
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.ServicePath).To(Equal("bborbe/example"))
	})

	It("defaults pushSecret and deadlineSeconds from the reference renderer", func() {
		// A repo that opts in with only autoBuild + destinations must still
		// render a valid Job: the template's secret mount needs a name, and the
		// renderer substitutes activeDeadlineSeconds unconditionally, so a zero
		// would render `activeDeadlineSeconds: 0` and be rejected by the API
		// server.
		cfg, err := build.ParseBuildConfig(
			ctx,
			[]byte("dockerBuild:\n  autoBuild: true\n  destinations: [dockerhub]\n"),
			"bborbe/example",
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.PushSecret).To(Equal(build.DefaultPushSecret))
		Expect(cfg.DeadlineSeconds).To(Equal(build.DefaultDeadlineSeconds))
	})

	It("keeps an explicitly configured pushSecret and deadlineSeconds", func() {
		cfg, err := build.ParseBuildConfig(
			ctx,
			[]byte("dockerBuild:\n  autoBuild: true\n  destinations: [dockerhub]\n"+
				"  pushSecret: other-secret\n  deadlineSeconds: 1200\n"),
			"bborbe/example",
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.PushSecret).To(Equal("other-secret"))
		Expect(cfg.DeadlineSeconds).To(Equal(1200))
	})

	It("defaults gitSecret and mintImage from the reference renderer", func() {
		// A mint-template repo that opts in with only autoBuild + destinations
		// must still render: the template's mint-token container needs both the
		// Secret name and a resolvable image digest.
		cfg, err := build.ParseBuildConfig(
			ctx,
			[]byte("dockerBuild:\n  autoBuild: true\n  destinations: [dockerhub]\n"),
			"bborbe/example",
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.GitSecret).To(Equal(build.DefaultGitSecret))
		Expect(cfg.MintImage).To(Equal(build.DefaultMintImage))
	})

	It("keeps an explicitly configured gitSecret and mintImage", func() {
		cfg, err := build.ParseBuildConfig(
			ctx,
			[]byte("dockerBuild:\n  autoBuild: true\n  destinations: [dockerhub]\n"+
				"  gitSecret: git-app-other\n  mintImage: registry.example/mint@sha256:abc123\n"),
			"bborbe/example",
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.GitSecret).To(Equal("git-app-other"))
		Expect(cfg.MintImage).To(Equal("registry.example/mint@sha256:abc123"))
	})

	It("rejects a config with no destinations — there is no image to build", func() {
		cfg, err := build.ParseBuildConfig(
			ctx, []byte("dockerBuild:\n  autoBuild: true\n"), "bborbe/example",
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Validate(ctx)).To(HaveOccurred())
	})

	DescribeTable("defaults pushSecret from the single destination class",
		func(dest, expected string) {
			cfg, err := build.ParseBuildConfig(
				ctx,
				[]byte("dockerBuild:\n  autoBuild: true\n  destinations: ["+dest+"]\n"),
				"bborbe/example",
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.PushSecret).To(Equal(expected))
		},
		Entry("internal resolves the nuke secret", "internal", "docker"),
		Entry("dockerhub resolves the default", "dockerhub", build.DefaultPushSecret),
		Entry("ghcr resolves the default", "ghcr", build.DefaultPushSecret),
	)

	It("keeps an explicit pushSecret for a single destination", func() {
		cfg, err := build.ParseBuildConfig(
			ctx,
			[]byte("dockerBuild:\n  autoBuild: true\n  destinations: [internal]\n"+
				"  pushSecret: explicit-secret\n"),
			"bborbe/example",
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.PushSecret).To(Equal("explicit-secret"))
	})

	It("leaves pushSecret empty for multiple destinations without a scalar", func() {
		cfg, err := build.ParseBuildConfig(
			ctx,
			[]byte("dockerBuild:\n  autoBuild: true\n  destinations: [dockerhub, internal]\n"),
			"bborbe/example",
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.PushSecret).To(BeEmpty())
	})
})

//nolint:gosec // G101: the values are template placeholders, never credentials.
const secretManifest = `apiVersion: batch/v1
kind: Job
metadata:
  name: __JOB_NAME__
  namespace: build
spec:
  template:
    spec:
      volumes:
        - name: docker-config
          secret:
            secretName: __PUSH_SECRET__
      containers:
        - name: build
          image: __IMAGE__:__TAG__
`

var _ = Describe("Resolved push secrets", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("mounts the push secret for each destination class", func() {
		cfg, err := build.ParseBuildConfig(
			ctx,
			[]byte("dockerBuild:\n  autoBuild: true\n  destinations: [dockerhub, internal]\n"),
			"bborbe/example",
		)
		Expect(err).NotTo(HaveOccurred())

		targets, err := cfg.Targets(ctx, "bborbe/example")
		Expect(err).NotTo(HaveOccurred())
		Expect(targets).To(HaveLen(2))

		expected := map[build.Destination]string{
			build.DestinationDockerHub: "buildkit-push",
			build.DestinationInternal:  "docker",
		}
		for _, target := range targets {
			p := renderParams()
			p.Image = target.ImageRepository
			p.PushSecret = target.PushSecret
			job, err := build.RenderJob(ctx, []byte(secretManifest), p)
			Expect(err).NotTo(HaveOccurred())
			Expect(job.Spec.Template.Spec.Volumes).To(HaveLen(1))
			Expect(job.Spec.Template.Spec.Volumes[0].Secret.SecretName).To(
				Equal(expected[target.Destination]),
			)
		}

		cfg, err = build.ParseBuildConfig(
			ctx,
			[]byte("dockerBuild:\n  autoBuild: true\n  destinations: [dockerhub]\n"+
				"  pushSecret: registry-secret\n"),
			"bborbe/example",
		)
		Expect(err).NotTo(HaveOccurred())
		targets, err = cfg.Targets(ctx, "bborbe/example")
		Expect(err).NotTo(HaveOccurred())
		Expect(targets).To(HaveLen(1))
		p := renderParams()
		p.Image = targets[0].ImageRepository
		p.PushSecret = targets[0].PushSecret
		job, err := build.RenderJob(ctx, []byte(secretManifest), p)
		Expect(err).NotTo(HaveOccurred())
		Expect(job.Spec.Template.Spec.Volumes[0].Secret.SecretName).To(Equal("registry-secret"))
	})
})

var _ = Describe("DefaultPushSecretFor", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	DescribeTable("resolves each class default",
		func(dest build.Destination, expected string) {
			secret, err := build.DefaultPushSecretFor(ctx, dest)
			Expect(err).NotTo(HaveOccurred())
			Expect(secret).To(Equal(expected))
		},
		Entry("dockerhub", build.DestinationDockerHub, "buildkit-push"),
		Entry("ghcr", build.DestinationGHCR, "buildkit-push"),
		Entry("internal", build.DestinationInternal, "docker"),
	)

	It("rejects an unknown class", func() {
		_, err := build.DefaultPushSecretFor(ctx, build.Destination("dockerhub-typo"))
		Expect(err).To(HaveOccurred())
		Expect(stderrors.Is(err, build.ErrUnknownDestination)).To(BeTrue())
	})
})

var _ = Describe("Config.Targets", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("resolves each class default and image repository for multiple destinations", func() {
		cfg := build.Config{Destinations: []string{"dockerhub", "internal"}}

		targets, err := cfg.Targets(ctx, "bborbe/example")
		Expect(err).NotTo(HaveOccurred())
		Expect(targets).To(Equal([]build.ResolvedTarget{
			{
				Destination:     build.DestinationDockerHub,
				ImageRepository: "docker.io/bborbe/example",
				PushSecret:      "buildkit-push",
			},
			{
				Destination:     build.DestinationInternal,
				ImageRepository: "docker.prod.nuke.benjamin-borbe.de:443/bborbe/example",
				PushSecret:      "docker",
			},
		}))
	})

	It("applies an explicit scalar push secret to every destination", func() {
		cfg := build.Config{
			Destinations: []string{"dockerhub", "ghcr"},
			PushSecret:   "registry-secret",
		}

		targets, err := cfg.Targets(ctx, "bborbe/example")
		Expect(err).NotTo(HaveOccurred())
		Expect(targets).To(HaveLen(2))
		for _, target := range targets {
			Expect(target.PushSecret).To(Equal("registry-secret"))
		}
	})

	It("keeps an empty push secret for a single destination", func() {
		cfg := build.Config{Destinations: []string{"dockerhub"}}

		targets, err := cfg.Targets(ctx, "bborbe/example")
		Expect(err).NotTo(HaveOccurred())
		Expect(targets).To(HaveLen(1))
		Expect(targets[0].PushSecret).To(BeEmpty())
	})

	It("rejects a config with no destinations", func() {
		cfg := build.Config{}

		_, err := cfg.Targets(ctx, "bborbe/example")
		Expect(err).To(HaveOccurred())
		Expect(stderrors.Is(err, build.ErrBuildNotConfigured)).To(BeTrue())
	})

	It("rejects duplicate destination classes", func() {
		cfg := build.Config{Destinations: []string{"dockerhub", "dockerhub"}}

		Expect(cfg.Validate(ctx)).To(HaveOccurred())
		_, err := cfg.Targets(ctx, "bborbe/example")
		Expect(err).To(HaveOccurred())
		Expect(stderrors.Is(err, build.ErrBuildNotConfigured)).To(BeTrue())
	})
})
