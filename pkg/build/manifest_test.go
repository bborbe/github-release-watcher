// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package build_test

import (
	"context"
	"errors"
	"strings"

	"github.com/bborbe/github-release-watcher/pkg/build"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
)

// renderParams is a complete, valid params set. Individual tests override the
// field under test so a failure names one omission rather than several.
func renderParams() build.RenderParams {
	return build.RenderParams{
		JobName:              "build-example-v1-2-3-20260101-000000-abcd",
		RepoURL:              "https://github.com/bborbe/example.git",
		Ref:                  "refs/tags/v1.2.3",
		Tag:                  "v1.2.3",
		Dockerfile:           "Dockerfile",
		Image:                "docker.io/bborbe/example",
		Push:                 true,
		PushSecret:           "registry-secret",
		DeadlineSeconds:      900,
		SourceDateEpoch:      1767225600,
		ServicePath:          "bborbe/example",
		GitAppID:             3798945,
		GitAppInstallationID: 134414316,
	}
}

//nolint:gosec // G101: the values are template placeholders, never credentials.
const tokenManifest = `apiVersion: batch/v1
kind: Job
metadata:
  name: __JOB_NAME__
  namespace: build
  annotations:
    build.benjamin-borbe.de/service: __SERVICE_PATH__
spec:
  activeDeadlineSeconds: __DEADLINE_SECONDS__
  template:
    spec:
      containers:
        - name: build
          image: __IMAGE__:__TAG__
          env:
            - name: SOURCE_DATE_EPOCH
              value: "__SOURCE_DATE_EPOCH__"
          args:
            - --ref=__REF__
            - --repo=__REPO_URL__
            - --dockerfile=__DOCKERFILE__
            - --push=__PUSH__
            - --secret=__PUSH_SECRET__
            - --context=__CONTEXT_PATH__
            - --dockerfile-path=__DOCKERFILE_PATH__
            - --git-secret=__GIT_SECRET__
            - --mint-image=__MINT_IMAGE__
            - --app-id=__GIT_APP_ID__
            - --installation-id=__GIT_APP_INSTALLATION_ID__
`

var _ = Describe("RenderJob", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("substitutes every canonical token", func() {
		job, err := build.RenderJob(ctx, []byte(tokenManifest), renderParams())
		Expect(err).NotTo(HaveOccurred())

		Expect(job.Name).To(Equal("build-example-v1-2-3-20260101-000000-abcd"))
		Expect(job.Namespace).To(Equal("build"))
		Expect(job.Annotations).To(HaveKeyWithValue(
			"build.benjamin-borbe.de/service", "bborbe/example",
		))
		Expect(*job.Spec.ActiveDeadlineSeconds).To(Equal(int64(900)))
		Expect(build.JobImage(job)).To(Equal("docker.io/bborbe/example:v1.2.3"))
		Expect(job.Spec.Template.Spec.Containers[0].Args).To(Equal([]string{
			"--ref=refs/tags/v1.2.3",
			"--repo=https://github.com/bborbe/example.git",
			"--dockerfile=Dockerfile",
			"--push=true",
			"--secret=registry-secret",
			"--context=/src",
			"--dockerfile-path=/src",
			"--git-secret=git-app",
			"--mint-image=" + build.DefaultMintImage,
			"--app-id=3798945",
			"--installation-id=134414316",
		}))
	})

	It("substitutes the mint credential overrides from the render params", func() {
		p := renderParams()
		p.GitSecret = "git-app-other"
		p.MintImage = "registry.example/mint@sha256:abc123"
		p.GitAppID = 42
		p.GitAppInstallationID = 99
		job, err := build.RenderJob(ctx, []byte(tokenManifest), p)
		Expect(err).NotTo(HaveOccurred())
		Expect(job.Spec.Template.Spec.Containers[0].Args).To(ContainElements(
			"--git-secret=git-app-other",
			"--mint-image=registry.example/mint@sha256:abc123",
			"--app-id=42",
			"--installation-id=99",
		))
	})

	It("leaves the App id tokens unreplaced when the dispatcher has no App identity", func() {
		// Rendering 0 into a mint-token command would fail inside the pod,
		// where it reads as a build bug. Leaving the token unreplaced makes the
		// dispatch fail closed with ErrUnrenderedToken instead.
		p := renderParams()
		p.GitAppID = 0
		_, err := build.RenderJob(ctx, []byte(tokenManifest), p)
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, build.ErrUnrenderedToken)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("__GIT_APP_ID__"))
	})

	It("fails rather than creating a Job with a surviving token", func() {
		// This is the whole point of the unrendered check: a literal __REPO_URL__
		// in a Job spec fails minutes later inside the pod, where it reads as a
		// build bug rather than a contract bug.
		raw := []byte(tokenManifest + "            - --extra=__NOT_A_KNOWN_TOKEN__\n")
		_, err := build.RenderJob(ctx, raw, renderParams())
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, build.ErrUnrenderedToken)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("__NOT_A_KNOWN_TOKEN__"))
	})

	It("rejects a zero source date epoch before substituting anything", func() {
		// A zero passes every textual substitution and then fails inside the
		// build container, which compares the cloned commit's epoch to it.
		p := renderParams()
		p.SourceDateEpoch = 0
		_, err := build.RenderJob(ctx, []byte(tokenManifest), p)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("source date epoch"))
	})

	It("deletes the nodeSelector line when no host is given", func() {
		// Empty must mean "no selector": substituting "" into the flow map
		// yields `{kubernetes.io/hostname: }`, which is not a node selector.
		raw := []byte(`apiVersion: batch/v1
kind: Job
metadata:
  name: __JOB_NAME__
spec:
  template:
    spec:
      nodeSelector: {kubernetes.io/hostname: __NODE_SELECTOR__}
      containers:
        - name: build
          image: __IMAGE__:__TAG__
`)
		job, err := build.RenderJob(ctx, raw, renderParams())
		Expect(err).NotTo(HaveOccurred())
		Expect(job.Spec.Template.Spec.NodeSelector).To(BeEmpty())
	})

	It("pins the nodeSelector to the given hostname", func() {
		raw := []byte(`apiVersion: batch/v1
kind: Job
metadata:
  name: __JOB_NAME__
spec:
  template:
    spec:
      nodeSelector: {kubernetes.io/hostname: __NODE_SELECTOR__}
      containers:
        - name: build
          image: __IMAGE__:__TAG__
`)
		p := renderParams()
		p.NodeSelector = "sun-k3s-worker-0"
		job, err := build.RenderJob(ctx, raw, p)
		Expect(err).NotTo(HaveOccurred())
		Expect(job.Spec.Template.Spec.NodeSelector).To(HaveKeyWithValue(
			"kubernetes.io/hostname", "sun-k3s-worker-0",
		))
	})

	It("derives a monorepo context path from the service path", func() {
		raw := []byte(`apiVersion: batch/v1
kind: Job
metadata:
  name: __JOB_NAME__
spec:
  template:
    spec:
      containers:
        - name: build
          image: __IMAGE__:__TAG__
          args: ["--context=__CONTEXT_PATH__"]
`)
		p := renderParams()
		p.ServicePath = "bborbe/monorepo/services/api"
		job, err := build.RenderJob(ctx, raw, p)
		Expect(err).NotTo(HaveOccurred())
		Expect(job.Spec.Template.Spec.Containers[0].Args).
			To(Equal([]string{"--context=/src/services/api"}))
	})

	It("rejects a manifest that is not valid YAML", func() {
		_, err := build.RenderJob(ctx, []byte("{not yaml"), renderParams())
		Expect(err).To(HaveOccurred())
	})

	// Regression, 2026-12: `hack/build-cluster.sh` (the reference renderer)
	// substitutes __DOCKER_REGISTRY__ and __NAMESPACE__; this package did not,
	// so every repo whose manifest carried either token skipped with
	// reason=unrendered_token and never published an image. Six release tags on
	// bborbe/agent-sentry-issue-analyzer were lost this way.
	It("renders the reference renderer's base-image registry token", func() {
		raw := []byte(`apiVersion: batch/v1
kind: Job
metadata:
  name: __JOB_NAME__
spec:
  template:
    spec:
      containers:
        - name: build
          image: __IMAGE__:__TAG__
          args:
            - --opt=build-arg:DOCKER_REGISTRY=__DOCKER_REGISTRY__
`)
		job, err := build.RenderJob(ctx, raw, renderParams())
		Expect(err).NotTo(HaveOccurred())
		Expect(job.Spec.Template.Spec.Containers[0].Args).
			To(Equal([]string{"--opt=build-arg:DOCKER_REGISTRY=docker.io"}))
	})

	It("honours an explicit docker registry instead of the default", func() {
		raw := []byte(`apiVersion: batch/v1
kind: Job
metadata:
  name: __JOB_NAME__
spec:
  template:
    spec:
      containers:
        - name: build
          image: __IMAGE__:__TAG__
          args: ["--opt=build-arg:DOCKER_REGISTRY=__DOCKER_REGISTRY__"]
`)
		p := renderParams()
		p.DockerRegistry = "docker.prod.nuke.benjamin-borbe.de:443"
		job, err := build.RenderJob(ctx, raw, p)
		Expect(err).NotTo(HaveOccurred())
		Expect(job.Spec.Template.Spec.Containers[0].Args).
			To(Equal([]string{
				"--opt=build-arg:DOCKER_REGISTRY=docker.prod.nuke.benjamin-borbe.de:443",
			}))
	})

	It("renders the reference renderer's namespace token", func() {
		raw := []byte(`apiVersion: batch/v1
kind: Job
metadata:
  name: __JOB_NAME__
  namespace: __NAMESPACE__
spec:
  template:
    spec:
      containers:
        - name: build
          image: __IMAGE__:__TAG__
`)
		job, err := build.RenderJob(ctx, raw, renderParams())
		Expect(err).NotTo(HaveOccurred())
		Expect(job.Namespace).To(Equal(build.DefaultBuildNamespace))
	})

	It("renders a manifest carrying both reference-only tokens", func() {
		// The whole-manifest shape of bborbe/agent-pi, which carries both.
		raw := []byte(`apiVersion: batch/v1
kind: Job
metadata:
  name: __JOB_NAME__
  namespace: __NAMESPACE__
spec:
  activeDeadlineSeconds: __DEADLINE_SECONDS__
  template:
    spec:
      containers:
        - name: build
          image: __IMAGE__:__TAG__
          env:
            - name: SOURCE_DATE_EPOCH
              value: "__SOURCE_DATE_EPOCH__"
          args:
            - --ref=__REF__
            - --repo=__REPO_URL__
            - --dockerfile=__DOCKERFILE__
            - --push=__PUSH__
            - --secret=__PUSH_SECRET__
            - --opt=build-arg:DOCKER_REGISTRY=__DOCKER_REGISTRY__
`)
		job, err := build.RenderJob(ctx, raw, renderParams())
		Expect(err).NotTo(HaveOccurred())
		Expect(job.Namespace).To(Equal(build.DefaultBuildNamespace))
		Expect(job.Spec.Template.Spec.Containers[0].Args).To(ContainElement(
			"--opt=build-arg:DOCKER_REGISTRY=docker.io",
		))
	})
})

var _ = Describe("token constants", func() {
	It("declares every token exactly once and never as an alias", func() {
		// A duplicate value means one substitution silently wins and the other
		// token can never render — the failure mode is a skip, not a compile
		// error, so it is pinned here instead.
		tokens := []string{
			build.TokenJobName,
			build.TokenRepoURL,
			build.TokenRef,
			build.TokenTag,
			build.TokenDockerfile,
			build.TokenImage,
			build.TokenPush,
			build.TokenPushSecret,
			build.TokenDeadlineSeconds,
			build.TokenSourceDateEpoch,
			build.TokenServicePath,
			build.TokenContextPath,
			build.TokenDockerfilePath,
			build.TokenDockerRegistry,
			build.TokenNamespace,
			build.TokenNodeSelector,
			build.TokenGitSecret,
			build.TokenMintImage,
			build.TokenGitAppID,
			build.TokenGitAppInstallationID,
		}
		seen := make(map[string]struct{}, len(tokens))
		for _, t := range tokens {
			Expect(t).To(MatchRegexp(`^__[A-Z0-9_]+__$`))
			_, dup := seen[t]
			Expect(dup).To(BeFalse(), "duplicate token %s", t)
			seen[t] = struct{}{}
		}
		Expect(tokens).To(HaveLen(len(seen)))
	})
})

var _ = Describe("NewJobName", func() {
	It("is unique per dispatch even for the same tag", func() {
		// Uniqueness is required by the template: a tag-derived name collides on
		// a second run and a finished Job blocks a same-name re-create for its
		// whole TTL. Idempotency is the dispatcher's pre-create lookup instead.
		a := build.NewJobName("bborbe/example", "v1.2.3")
		b := build.NewJobName("bborbe/example", "v1.2.3")
		Expect(a).NotTo(Equal(b))
	})

	It("names the tag so the job is traceable to its release", func() {
		Expect(build.NewJobName("bborbe/example", "v1.2.3")).
			To(ContainSubstring("build-example-v1-2-3-"))
	})

	It("reduces tag characters that are illegal in a DNS label", func() {
		Expect(build.NewJobName("bborbe/example", "v1.2.3_rc+1")).
			To(ContainSubstring("build-example-v1-2-3-rc-1-"))
	})

	It("stays within the 63-character DNS label limit", func() {
		long := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		Expect(len(build.NewJobName("bborbe/example", long))).To(BeNumerically("<=", 63))
	})

	It("keeps the unique suffix when the name is truncated", func() {
		long := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		a := build.NewJobName("bborbe/example", long)
		b := build.NewJobName("bborbe/example", long)
		Expect(a).NotTo(Equal(b))
		Expect(a).To(HaveLen(63))
		Expect(a[len(a)-4:]).To(MatchRegexp(`^[a-z0-9]{4}$`))
	})
})

var _ = Describe("JobImage", func() {
	It("returns empty for a job with no containers", func() {
		Expect(build.JobImage(batchv1.Job{})).To(BeEmpty())
	})
})

var _ = Describe("ParseGoVersion", func() {
	It("reads the go directive", func() {
		Expect(build.ParseGoVersion([]byte("module example\n\ngo 1.27.5\n\nrequire (\n)\n"))).
			To(Equal("1.27.5"))
	})

	It("ignores a toolchain line", func() {
		Expect(build.ParseGoVersion([]byte("module example\n\ngo 1.27.5\ntoolchain go1.27.6\n"))).
			To(Equal("1.27.5"))
	})

	It("returns empty when the file has no go directive", func() {
		Expect(build.ParseGoVersion([]byte("module example\n"))).To(BeEmpty())
	})

	It("derives the golang image from the directive", func() {
		Expect(build.VendorGoImage("1.27.5")).To(Equal("golang:1.27.5"))
		Expect(build.VendorGoImage("")).To(BeEmpty())
	})
})

var _ = Describe("RenderJob vendor image", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	const vendorManifest = `apiVersion: batch/v1
kind: Job
metadata:
  name: __JOB_NAME__
spec:
  template:
    spec:
      initContainers:
        - name: clone
          image: alpine/git:v2.54.0
        - name: vendor
          image: golang:1.27.4
      containers:
        - name: build
          image: __IMAGE__:__TAG__
`

	It("overrides the vendor init container image with the go.mod-derived image", func() {
		p := renderParams()
		p.VendorGoImage = "golang:1.27.5"
		job, err := build.RenderJob(ctx, []byte(vendorManifest), p)
		Expect(err).NotTo(HaveOccurred())
		Expect(job.Spec.Template.Spec.InitContainers).To(HaveLen(2))
		Expect(job.Spec.Template.Spec.InitContainers[0].Image).To(Equal("alpine/git:v2.54.0"))
		Expect(job.Spec.Template.Spec.InitContainers[1].Image).To(Equal("golang:1.27.5"))
	})

	It("leaves the vendor image untouched when no go version is derived", func() {
		job, err := build.RenderJob(ctx, []byte(vendorManifest), renderParams())
		Expect(err).NotTo(HaveOccurred())
		Expect(job.Spec.Template.Spec.InitContainers[1].Image).To(Equal("golang:1.27.4"))
	})
})

var _ = Describe("RenderJob buildkitd GC keepstorage", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	const flagsManifest = `apiVersion: batch/v1
kind: Job
metadata:
  name: __JOB_NAME__
spec:
  template:
    spec:
      containers:
        - name: build
          image: __IMAGE__:__TAG__
          env:
            - name: BUILDKITD_FLAGS
              value: "--oci-worker-no-process-sandbox"
            - name: DOCKER_CONFIG
              value: "/docker-config"
`

	It("appends the keepstorage flag to the build container's BUILDKITD_FLAGS", func() {
		p := renderParams()
		p.BuildkitdGCKeepStorage = "1024,16384,6144"
		job, err := build.RenderJob(ctx, []byte(flagsManifest), p)
		Expect(err).NotTo(HaveOccurred())
		Expect(job.Spec.Template.Spec.Containers[0].Env[0].Value).
			To(Equal("--oci-worker-no-process-sandbox --oci-worker-gc-keepstorage=1024,16384,6144"))
	})

	It("leaves the flags untouched when no keepstorage value is set", func() {
		job, err := build.RenderJob(ctx, []byte(flagsManifest), renderParams())
		Expect(err).NotTo(HaveOccurred())
		Expect(job.Spec.Template.Spec.Containers[0].Env[0].Value).
			To(Equal("--oci-worker-no-process-sandbox"))
	})

	It("does not duplicate the flag when the manifest already carries it", func() {
		p := renderParams()
		p.BuildkitdGCKeepStorage = "1024,16384,6144"
		manifest := strings.Replace(
			flagsManifest,
			"--oci-worker-no-process-sandbox",
			"--oci-worker-no-process-sandbox --oci-worker-gc-keepstorage=512,1024,2048",
			1,
		)
		job, err := build.RenderJob(ctx, []byte(manifest), p)
		Expect(err).NotTo(HaveOccurred())
		Expect(job.Spec.Template.Spec.Containers[0].Env[0].Value).
			To(Equal("--oci-worker-no-process-sandbox --oci-worker-gc-keepstorage=512,1024,2048"))
	})

	It("adds BUILDKITD_FLAGS when the build container has no env", func() {
		p := renderParams()
		p.BuildkitdGCKeepStorage = "1024,16384,6144"
		manifest := strings.Replace(flagsManifest, `          env:
            - name: BUILDKITD_FLAGS
              value: "--oci-worker-no-process-sandbox"
            - name: DOCKER_CONFIG
              value: "/docker-config"
`, "", 1)
		job, err := build.RenderJob(ctx, []byte(manifest), p)
		Expect(err).NotTo(HaveOccurred())
		Expect(job.Spec.Template.Spec.Containers[0].Env).To(HaveLen(1))
		Expect(job.Spec.Template.Spec.Containers[0].Env[0].Name).To(Equal("BUILDKITD_FLAGS"))
		Expect(job.Spec.Template.Spec.Containers[0].Env[0].Value).
			To(Equal("--oci-worker-gc-keepstorage=1024,16384,6144"))
	})
})

var _ = Describe("RenderJob buildkitd volume claim", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	const claimManifest = `apiVersion: batch/v1
kind: Job
metadata:
  name: __JOB_NAME__
spec:
  template:
    spec:
      containers:
        - name: build
          image: __IMAGE__:__TAG__
          volumeMounts:
            - name: buildkitd
              mountPath: /home/user/.local/share/buildkit
      volumes:
        - name: src
          emptyDir: {}
        - name: buildkitd
          emptyDir: {}
`

	It("replaces the buildkitd emptyDir with the claim and sets fsGroup 1000", func() {
		p := renderParams()
		p.BuildkitdVolumeClaim = "build-x-buildkitd"
		job, err := build.RenderJob(ctx, []byte(claimManifest), p)
		Expect(err).NotTo(HaveOccurred())
		volumes := job.Spec.Template.Spec.Volumes
		Expect(volumes[1].Name).To(Equal("buildkitd"))
		Expect(volumes[1].EmptyDir).To(BeNil())
		Expect(volumes[1].PersistentVolumeClaim).NotTo(BeNil())
		Expect(volumes[1].PersistentVolumeClaim.ClaimName).To(Equal("build-x-buildkitd"))
		Expect(job.Spec.Template.Spec.SecurityContext).NotTo(BeNil())
		Expect(job.Spec.Template.Spec.SecurityContext.FSGroup).NotTo(BeNil())
		Expect(*job.Spec.Template.Spec.SecurityContext.FSGroup).To(Equal(int64(1000)))
	})

	It("leaves the emptyDir untouched when no claim is set", func() {
		job, err := build.RenderJob(ctx, []byte(claimManifest), renderParams())
		Expect(err).NotTo(HaveOccurred())
		Expect(job.Spec.Template.Spec.Volumes[1].EmptyDir).NotTo(BeNil())
		Expect(job.Spec.Template.Spec.Volumes[1].PersistentVolumeClaim).To(BeNil())
		Expect(job.Spec.Template.Spec.SecurityContext).To(BeNil())
	})
})
