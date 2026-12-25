// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package build_test

import (
	"context"
	stderrors "errors"

	"github.com/bborbe/errors"
	"github.com/bborbe/github-release-watcher/mocks"
	"github.com/bborbe/github-release-watcher/pkg"
	"github.com/bborbe/github-release-watcher/pkg/build"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	validation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/kubernetes/fake"
)

// buildJobManifest is a minimal in-repo build recipe in the canonical dialect.
const buildJobManifest = `apiVersion: batch/v1
kind: Job
metadata:
  name: __JOB_NAME__
  namespace: build
  annotations:
    build.benjamin-borbe.de/service: __SERVICE_PATH__
spec:
  template:
    spec:
      containers:
        - name: build
          image: __IMAGE__:__TAG__
      restartPolicy: Never
`

// runMultiDestinationDispatch wires fresh fakes and dispatches one request, so
// each aggregate-contract clause starts from a clean counter state.
func runMultiDestinationDispatch(
	ctx context.Context,
	cfg build.Config,
	activeJobs []build.ActiveJob,
	exists func(context.Context, string, build.Credentials) (bool, error),
) (build.Result, *mocks.BuildJobCreator, *mocks.BuildMetrics, error) {
	configs := new(mocks.BuildConfigProvider)
	manifests := new(mocks.BuildManifestLoader)
	images := new(mocks.BuildImageChecker)
	creds := new(mocks.BuildCredentialReader)
	jobs := new(mocks.BuildJobCreator)
	epochs := new(mocks.BuildCommitEpochProvider)
	active := new(mocks.BuildJobLister)
	metrics := new(mocks.BuildMetrics)
	files := new(mocks.BuildFileFetcher)
	configs.ConfigReturns(cfg, nil)
	manifests.LoadBuildJobManifestReturns([]byte(buildJobManifest), nil)
	if exists != nil {
		images.ExistsCalls(exists)
	} else {
		images.ExistsReturns(false, nil)
	}
	creds.CredentialsReturns(build.Credentials{}, nil)
	epochs.CommitEpochReturns(1767225600, nil)
	active.ActiveByTagReturns(activeJobs, nil)
	files.GetFileContentReturns(nil, nil)
	jobs.CreateReturns(nil)
	dispatcher := build.NewDispatcher(build.Deps{
		Manifests:   manifests,
		Jobs:        jobs,
		Images:      images,
		Credentials: creds,
		Configs:     configs,
		Epochs:      epochs,
		ActiveJobs:  active,
		Metrics:     metrics,
		Files:       files,
	})
	result, err := dispatcher.DispatchAndReport(
		ctx, build.Request{Repo: "bborbe/example", Tag: "v1.2.3"}, build.TriggerWebhook,
	)
	return result, jobs, metrics, err
}

// expectConfigSkip asserts a config-level gate short-circuits before any
// destination resolves or any Job is created.
func expectConfigSkip(
	ctx context.Context,
	cfg build.Config,
	handled bool,
	reason build.Reason,
) {
	result, jobs, _, err := runMultiDestinationDispatch(ctx, cfg, nil, nil)
	Expect(err).NotTo(HaveOccurred())
	Expect(result.Handled()).To(Equal(handled))
	Expect(result.Reason).To(Equal(reason))
	Expect(jobs.CreateCallCount()).To(Equal(0))
}

var _ = Describe("Dispatcher", func() {
	var (
		ctx        context.Context
		configs    *mocks.BuildConfigProvider
		manifests  *mocks.BuildManifestLoader
		images     *mocks.BuildImageChecker
		creds      *mocks.BuildCredentialReader
		jobs       *mocks.BuildJobCreator
		epochs     *mocks.BuildCommitEpochProvider
		active     *mocks.BuildJobLister
		metrics    *mocks.BuildMetrics
		files      *mocks.BuildFileFetcher
		dispatcher build.Dispatcher
		req        build.Request
	)

	BeforeEach(func() {
		ctx = context.Background()
		configs = new(mocks.BuildConfigProvider)
		manifests = new(mocks.BuildManifestLoader)
		images = new(mocks.BuildImageChecker)
		creds = new(mocks.BuildCredentialReader)
		jobs = new(mocks.BuildJobCreator)
		epochs = new(mocks.BuildCommitEpochProvider)
		active = new(mocks.BuildJobLister)
		metrics = new(mocks.BuildMetrics)
		files = new(mocks.BuildFileFetcher)
		dispatcher = build.NewDispatcher(build.Deps{
			Manifests:   manifests,
			Jobs:        jobs,
			Images:      images,
			Credentials: creds,
			Configs:     configs,
			Epochs:      epochs,
			ActiveJobs:  active,
			Metrics:     metrics,
			Files:       files,
		})
		req = build.Request{Repo: "bborbe/example", Tag: "v1.2.3"}

		configs.ConfigReturns(build.Config{
			AutoBuild:       true,
			Destinations:    []string{"dockerhub"},
			PushSecret:      "registry-secret",
			DeadlineSeconds: 900,
		}, nil)
		manifests.LoadBuildJobManifestReturns([]byte(buildJobManifest), nil)
		images.ExistsReturns(false, nil)
		creds.CredentialsReturns(build.Credentials{}, nil)
		epochs.CommitEpochReturns(1767225600, nil)
		active.ActiveByTagReturns(nil, nil)
		files.GetFileContentReturns(nil, nil)
		jobs.CreateReturns(nil)
	})

	It("creates the build job for the tag", func() {
		Expect(dispatcher.Dispatch(ctx, req, build.TriggerWebhook)).To(Succeed())

		Expect(jobs.CreateCallCount()).To(Equal(1))
		_, job := jobs.CreateArgsForCall(0)
		Expect(job.Name).To(HavePrefix("build-example-v1-2-3-"))
		Expect(job.Namespace).To(Equal("build"))
		Expect(build.JobImage(job)).To(Equal("docker.io/bborbe/example:v1.2.3"))
		Expect(metrics.IncBuildDispatchedArgsForCall(0)).To(Equal("created"))
	})

	It("resolves the commit epoch for the ref being built", func() {
		// __SOURCE_DATE_EPOCH__ is validated inside the build container against
		// the cloned commit, so it must come from the ref, not from now().
		Expect(dispatcher.Dispatch(ctx, req, build.TriggerWebhook)).To(Succeed())

		_, repo, ref := epochs.CommitEpochArgsForCall(0)
		Expect(repo).To(Equal("bborbe/example"))
		Expect(ref).To(Equal("refs/tags/v1.2.3"))
	})

	It("reads the manifest at the tag being built", func() {
		Expect(dispatcher.Dispatch(ctx, req, build.TriggerWebhook)).To(Succeed())

		_, repo, tag := manifests.LoadBuildJobManifestArgsForCall(0)
		Expect(repo).To(Equal("bborbe/example"))
		Expect(tag).To(Equal("v1.2.3"))
	})

	It("derives the vendor init container image from go.mod at the tag", func() {
		manifests.LoadBuildJobManifestReturns([]byte(`apiVersion: batch/v1
kind: Job
metadata:
  name: __JOB_NAME__
  namespace: build
spec:
  template:
    spec:
      initContainers:
        - name: vendor
          image: golang:1.27.4
      containers:
        - name: build
          image: __IMAGE__:__TAG__
`), nil)
		files.GetFileContentReturns([]byte("module example\n\ngo 1.27.5\n"), nil)

		Expect(dispatcher.Dispatch(ctx, req, build.TriggerWebhook)).To(Succeed())

		_, repo, path, ref := files.GetFileContentArgsForCall(0)
		Expect(repo).To(Equal("bborbe/example"))
		Expect(path).To(Equal("go.mod"))
		Expect(ref).To(Equal("v1.2.3"))
		Expect(jobs.CreateCallCount()).To(Equal(1))
		_, job := jobs.CreateArgsForCall(0)
		Expect(job.Spec.Template.Spec.InitContainers).To(HaveLen(1))
		Expect(job.Spec.Template.Spec.InitContainers[0].Image).To(Equal("golang:1.27.5"))
	})

	It("skips a repo that did not opt into auto-build", func() {
		configs.ConfigReturns(build.Config{AutoBuild: false}, nil)

		Expect(dispatcher.Dispatch(ctx, req, build.TriggerWebhook)).To(Succeed())

		Expect(jobs.CreateCallCount()).To(Equal(0))
		Expect(manifests.LoadBuildJobManifestCallCount()).To(Equal(0))
		Expect(metrics.IncBuildDispatchedArgsForCall(0)).To(Equal("skipped"))
	})

	It("skips a repo whose destination class this build arm cannot resolve", func() {
		configs.ConfigReturns(build.Config{
			AutoBuild:    true,
			Destinations: []string{"dockerhub-typo"},
		}, nil)

		Expect(dispatcher.Dispatch(ctx, req, build.TriggerWebhook)).To(Succeed())

		Expect(jobs.CreateCallCount()).To(Equal(0),
			"a class that resolves to no registry must never reach a Job")
		Expect(manifests.LoadBuildJobManifestCallCount()).To(Equal(0))
		Expect(metrics.IncBuildDispatchedArgsForCall(0)).To(Equal("skipped"))
	})

	It("builds to the in-house registry for the internal class", func() {
		// The internal host carries a port, which is the case a naive
		// colon-means-tag check gets wrong.
		configs.ConfigReturns(build.Config{
			AutoBuild:       true,
			Destinations:    []string{"internal"},
			PushSecret:      "registry-secret",
			DeadlineSeconds: 900,
		}, nil)

		Expect(dispatcher.Dispatch(ctx, req, build.TriggerWebhook)).To(Succeed())

		Expect(jobs.CreateCallCount()).To(Equal(1))
		_, job := jobs.CreateArgsForCall(0)
		Expect(build.JobImage(job)).To(
			Equal("docker.prod.nuke.benjamin-borbe.de:443/bborbe/example:v1.2.3"))
		_, probed, _ := images.ExistsArgsForCall(0)
		Expect(probed).To(
			Equal("docker.prod.nuke.benjamin-borbe.de:443/bborbe/example:v1.2.3"))
	})

	It("skips a repo with no build recipe", func() {
		manifests.LoadBuildJobManifestReturns(nil, nil)

		Expect(dispatcher.Dispatch(ctx, req, build.TriggerWebhook)).To(Succeed())

		Expect(jobs.CreateCallCount()).To(Equal(0))
		Expect(metrics.IncBuildDispatchedArgsForCall(0)).To(Equal("skipped"))
	})

	It("skips rather than creating a Job with a surviving token", func() {
		manifests.LoadBuildJobManifestReturns(
			[]byte(buildJobManifest+"# __UNKNOWN_TOKEN__\n"), nil,
		)

		Expect(dispatcher.Dispatch(ctx, req, build.TriggerWebhook)).To(Succeed())

		Expect(jobs.CreateCallCount()).To(Equal(0),
			"a Job carrying a literal token fails minutes later in the pod")
		Expect(metrics.IncBuildDispatchedArgsForCall(0)).To(Equal("skipped"))
	})

	It("fails closed when the registry is unreachable", func() {
		// The whole point of the guard: an unreachable registry must not read
		// as "the image is absent, build it".
		images.ExistsReturns(false, errors.Errorf(ctx, "dial tcp: connection refused"))

		Expect(dispatcher.Dispatch(ctx, req, build.TriggerWebhook)).To(Succeed())

		Expect(jobs.CreateCallCount()).To(Equal(0),
			"an unreachable registry must never create a job")
		Expect(metrics.IncFilterSkippedCallCount()).To(Equal(1))
		Expect(metrics.IncFilterSkippedArgsForCall(0)).To(Equal("registry_unreachable"))
	})

	It("probes the registry as the principal the build pushes as", func() {
		// An anonymous probe is a different request than the build makes: on a
		// shared cluster egress it fails for reasons unrelated to whether the
		// image is there, and the fail-closed rule turns that into a skip.
		creds.CredentialsReturns(
			build.Credentials{Username: "robot", Password: "s3cret"}, nil,
		)

		Expect(dispatcher.Dispatch(ctx, req, build.TriggerWebhook)).To(Succeed())

		_, probed, got := images.ExistsArgsForCall(0)
		Expect(probed).To(Equal("docker.io/bborbe/example:v1.2.3"))
		Expect(got.Username).To(Equal("robot"))
		Expect(got.Password).To(Equal("s3cret"))
		_, namespace, secretName, _ := creds.CredentialsArgsForCall(0)
		Expect(namespace).To(Equal("build"))
		Expect(secretName).To(Equal("registry-secret"))
	})

	It("probes anonymously when no credential reader is wired", func() {
		// The backward-compatible path: a deployment without a reader must keep
		// behaving exactly as it did before credentials existed.
		dispatcher = build.NewDispatcher(build.Deps{
			Manifests:  manifests,
			Jobs:       jobs,
			Images:     images,
			Configs:    configs,
			Epochs:     epochs,
			ActiveJobs: active,
			Metrics:    metrics,
		})

		Expect(dispatcher.Dispatch(ctx, req, build.TriggerWebhook)).To(Succeed())

		_, _, got := images.ExistsArgsForCall(0)
		Expect(got.IsZero()).To(BeTrue())
		Expect(creds.CredentialsCallCount()).To(Equal(0))
	})

	It("probes anonymously when the repo configures no push secret", func() {
		configs.ConfigReturns(build.Config{
			AutoBuild:       true,
			Destinations:    []string{"dockerhub"},
			PushSecret:      "",
			DeadlineSeconds: 900,
		}, nil)

		Expect(dispatcher.Dispatch(ctx, req, build.TriggerWebhook)).To(Succeed())

		_, _, got := images.ExistsArgsForCall(0)
		Expect(got.IsZero()).To(BeTrue())
		Expect(creds.CredentialsCallCount()).To(Equal(0))
	})

	It("fails rather than probing anonymously when the credential lookup errors", func() {
		// Falling back to anonymous here would answer a different question than
		// the one that decides whether to build.
		creds.CredentialsReturns(build.Credentials{}, errors.Errorf(ctx, "forbidden"))

		err := dispatcher.Dispatch(ctx, req, build.TriggerWebhook)
		Expect(err).To(HaveOccurred())
		Expect(images.ExistsCallCount()).To(Equal(0))
		Expect(jobs.CreateCallCount()).To(Equal(0))
	})

	It("skips when the image is already published", func() {
		images.ExistsReturns(true, nil)

		Expect(dispatcher.Dispatch(ctx, req, build.TriggerWebhook)).To(Succeed())

		Expect(jobs.CreateCallCount()).To(Equal(0))
		Expect(metrics.IncFilterSkippedArgsForCall(0)).To(Equal("image_exists"))
	})

	It("treats a non-terminal job for the same service and tag as a no-op", func() {
		// Job names are unique per run, so idempotency is this lookup rather
		// than a name collision. Without it the webhook and the poll backstop
		// would both build one tag.
		active.ActiveByTagReturns(
			[]build.ActiveJob{{Name: "build-example-v1-2-3-old", Service: "bborbe/example"}},
			nil,
		)

		Expect(dispatcher.Dispatch(ctx, req, build.TriggerPoll)).To(Succeed())

		Expect(jobs.CreateCallCount()).To(Equal(0))
		Expect(metrics.IncBuildDispatchedArgsForCall(0)).To(Equal("exists"))
	})

	It("does not dedupe against a different service sharing the tag", func() {
		active.ActiveByTagReturns(
			[]build.ActiveJob{{Name: "other", Service: "bborbe/other"}}, nil,
		)

		Expect(dispatcher.Dispatch(ctx, req, build.TriggerWebhook)).To(Succeed())

		Expect(jobs.CreateCallCount()).To(Equal(1))
	})

	It("defers rather than failing when the build cap is reached", func() {
		// A queue, not an error: the tag is not going away, so the next poll
		// cycle retries.
		active.ActiveByTagReturns([]build.ActiveJob{
			{Name: "a", Service: "bborbe/other1"},
			{Name: "b", Service: "bborbe/other2"},
			{Name: "c", Service: "bborbe/other3"},
		}, nil)

		Expect(dispatcher.Dispatch(ctx, req, build.TriggerWebhook)).To(Succeed())

		Expect(jobs.CreateCallCount()).To(Equal(0))
		Expect(metrics.IncBuildDispatchedArgsForCall(0)).To(Equal("deferred"))
	})

	It("treats an existing job as a successful no-op", func() {
		jobs.CreateReturns(build.ErrJobAlreadyExists)

		Expect(dispatcher.Dispatch(ctx, req, build.TriggerPoll)).To(Succeed())

		Expect(metrics.IncBuildDispatchedArgsForCall(0)).To(Equal("exists"))
	})

	It("returns an error when job creation fails", func() {
		jobs.CreateReturns(errors.Errorf(ctx, "forbidden"))

		err := dispatcher.Dispatch(ctx, req, build.TriggerWebhook)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("create build job"))
		Expect(metrics.IncBuildDispatchedArgsForCall(0)).To(Equal("error"))
	})

	It("rejects a request with no tag", func() {
		err := dispatcher.Dispatch(
			ctx, build.Request{Repo: "bborbe/example"}, build.TriggerWebhook,
		)
		Expect(err).To(HaveOccurred())
		Expect(jobs.CreateCallCount()).To(Equal(0))
	})

	It("rejects a tag that is not a valid label value", func() {
		// The tag becomes app.kubernetes.io/version in the rendered Job and the
		// same key in the dedupe selector. A comma or `=` would break the
		// selector and let a second build through; `+` is valid in a git tag but
		// not in a label value, so the Job would be rejected after rendering.
		err := dispatcher.Dispatch(
			ctx, build.Request{Repo: "bborbe/example", Tag: "v1.2.3+build.7"},
			build.TriggerWebhook,
		)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("not a valid Kubernetes label value"))
		Expect(jobs.CreateCallCount()).To(Equal(0))
	})

	It("creates one build job per declared destination", func() {
		configs.ConfigReturns(build.Config{
			AutoBuild:       true,
			Destinations:    []string{"dockerhub", "internal"},
			PushSecret:      "",
			DeadlineSeconds: 900,
		}, nil)
		images.ExistsReturns(false, nil)

		Expect(dispatcher.Dispatch(ctx, req, build.TriggerWebhook)).To(Succeed())

		Expect(jobs.CreateCallCount()).To(Equal(2))
		byDest := map[string]batchv1.Job{}
		for i := 0; i < jobs.CreateCallCount(); i++ {
			_, job := jobs.CreateArgsForCall(i)
			dest, ok := job.Annotations[build.DestinationAnnotation]
			Expect(ok).To(BeTrue())
			byDest[dest] = job
		}
		Expect(byDest).To(HaveLen(2))
		dockerhub := byDest["dockerhub"]
		internal := byDest["internal"]
		Expect(build.JobImage(dockerhub)).To(Equal("docker.io/bborbe/example:v1.2.3"))
		Expect(build.JobImage(internal)).To(Equal(
			"docker.prod.nuke.benjamin-borbe.de:443/bborbe/example:v1.2.3"))
		Expect(dockerhub.Annotations[build.DestinationAnnotation]).To(Equal("dockerhub"))
		Expect(internal.Annotations[build.DestinationAnnotation]).To(Equal("internal"))
		Expect(dockerhub.Name).To(HavePrefix("build-example-v1-2-3-"))
		Expect(internal.Name).To(HavePrefix("build-example-v1-2-3-"))
		Expect(dockerhub.Name).NotTo(Equal(internal.Name))
	})

	It("dedupes per destination", func() {
		job := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "build-example-v1-2-3-existing",
				Namespace: build.DefaultBuildNamespace,
				Labels: map[string]string{
					"app.kubernetes.io/component": "build",
					"app.kubernetes.io/version":   "v1.2.3",
				},
				Annotations: map[string]string{
					"build.benjamin-borbe.de/service": "bborbe/example",
					build.DestinationAnnotation:       "dockerhub",
				},
			},
		}
		clientset := fake.NewSimpleClientset(job)
		dispatcher = build.NewDispatcher(build.Deps{
			Manifests:   manifests,
			Jobs:        jobs,
			Images:      images,
			Credentials: creds,
			Configs:     configs,
			Epochs:      epochs,
			ActiveJobs:  pkg.NewBuildJobLister(clientset),
			Metrics:     metrics,
			Files:       files,
		})
		configs.ConfigReturns(build.Config{
			AutoBuild:       true,
			Destinations:    []string{"dockerhub", "internal"},
			PushSecret:      "",
			DeadlineSeconds: 900,
		}, nil)
		images.ExistsReturns(false, nil)

		Expect(dispatcher.Dispatch(ctx, req, build.TriggerWebhook)).To(Succeed())

		Expect(jobs.CreateCallCount()).To(Equal(1))
		_, created := jobs.CreateArgsForCall(0)
		Expect(created.Annotations[build.DestinationAnnotation]).To(Equal("internal"))
	})

	It("treats a pre-change job as matching any destination", func() {
		job := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "build-example-v1-2-3-preexisting",
				Namespace: build.DefaultBuildNamespace,
				Labels: map[string]string{
					"app.kubernetes.io/component": "build",
					"app.kubernetes.io/version":   "v1.2.3",
				},
				Annotations: map[string]string{
					"build.benjamin-borbe.de/service": "bborbe/example",
				},
			},
		}
		clientset := fake.NewSimpleClientset(job)
		dispatcher = build.NewDispatcher(build.Deps{
			Manifests:   manifests,
			Jobs:        jobs,
			Images:      images,
			Credentials: creds,
			Configs:     configs,
			Epochs:      epochs,
			ActiveJobs:  pkg.NewBuildJobLister(clientset),
			Metrics:     metrics,
			Files:       files,
		})
		configs.ConfigReturns(build.Config{
			AutoBuild:       true,
			Destinations:    []string{"dockerhub", "internal"},
			PushSecret:      "",
			DeadlineSeconds: 900,
		}, nil)
		images.ExistsReturns(false, nil)

		result, err := dispatcher.DispatchAndReport(ctx, req, build.TriggerWebhook)
		Expect(err).NotTo(HaveOccurred())
		Expect(jobs.CreateCallCount()).To(Equal(0))
		Expect(result.Handled()).To(BeTrue())
	})

	It("builds only the destinations whose image is absent", func() {
		configs.ConfigReturns(build.Config{
			AutoBuild:       true,
			Destinations:    []string{"dockerhub", "internal"},
			PushSecret:      "",
			DeadlineSeconds: 900,
		}, nil)
		images.ExistsCalls(func(_ context.Context, ref string, _ build.Credentials) (bool, error) {
			return ref == "docker.io/bborbe/example:v1.2.3", nil
		})

		Expect(dispatcher.Dispatch(ctx, req, build.TriggerWebhook)).To(Succeed())

		Expect(jobs.CreateCallCount()).To(Equal(1))
		_, job := jobs.CreateArgsForCall(0)
		Expect(job.Annotations[build.DestinationAnnotation]).To(Equal("internal"))
		Expect(build.JobImage(job)).To(Equal(
			"docker.prod.nuke.benjamin-borbe.de:443/bborbe/example:v1.2.3"))
	})

	It("fails closed per destination", func() {
		configs.ConfigReturns(build.Config{
			AutoBuild:       true,
			Destinations:    []string{"dockerhub", "internal"},
			PushSecret:      "",
			DeadlineSeconds: 900,
		}, nil)
		images.ExistsCalls(func(_ context.Context, ref string, _ build.Credentials) (bool, error) {
			if ref == "docker.io/bborbe/example:v1.2.3" {
				return false, errors.Errorf(ctx, "dial tcp: connection refused")
			}
			return false, nil
		})

		Expect(dispatcher.Dispatch(ctx, req, build.TriggerWebhook)).To(Succeed())

		Expect(jobs.CreateCallCount()).To(Equal(1))
		_, job := jobs.CreateArgsForCall(0)
		Expect(job.Annotations[build.DestinationAnnotation]).To(Equal("internal"))
		Expect(metrics.IncFilterSkippedCallCount()).To(Equal(1))
		Expect(metrics.IncFilterSkippedArgsForCall(0)).To(Equal("registry_unreachable"))
	})

	It("requires every destination to be settled", func() {
		twoDest := build.Config{
			AutoBuild:       true,
			Destinations:    []string{"dockerhub", "internal"},
			PushSecret:      "",
			DeadlineSeconds: 900,
		}
		expectConfigSkip(ctx, build.Config{
			AutoBuild:    false,
			Destinations: []string{"dockerhub", "internal"},
		}, true, build.ReasonNoAutoBuild)
		expectConfigSkip(ctx, build.Config{
			AutoBuild:    true,
			Destinations: []string{"dockerhub", "dockerhub-typo"},
		}, false, build.ReasonNoBuildConfig)

		result, jobs, _, err := runMultiDestinationDispatch(ctx, twoDest, nil,
			func(context.Context, string, build.Credentials) (bool, error) { return true, nil })
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Handled()).To(BeTrue())
		Expect(result.JobName).To(BeEmpty())
		Expect(result.Reason).To(BeEmpty())
		Expect(jobs.CreateCallCount()).To(Equal(0))

		result, jobs, _, err = runMultiDestinationDispatch(ctx, twoDest, nil,
			func(_ context.Context, ref string, _ build.Credentials) (bool, error) {
				return ref == "docker.io/bborbe/example:v1.2.3", nil
			})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Handled()).To(BeTrue())
		Expect(result.Reason).To(BeEmpty())
		_, job := jobs.CreateArgsForCall(0)
		Expect(result.JobName).To(Equal(job.Name))

		result, jobs, _, err = runMultiDestinationDispatch(ctx, twoDest, nil,
			func(_ context.Context, ref string, _ build.Credentials) (bool, error) {
				if ref == "docker.io/bborbe/example:v1.2.3" {
					return false, errors.Errorf(ctx, "dial tcp: connection refused")
				}
				return false, nil
			})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Handled()).To(BeFalse())
		Expect(result.Reason).To(Equal(build.ReasonRegistryUnreachable))
		_, job = jobs.CreateArgsForCall(0)
		Expect(result.JobName).To(Equal(job.Name))

		result, jobs, _, err = runMultiDestinationDispatch(ctx, twoDest,
			[]build.ActiveJob{{
				Name:        "old",
				Service:     "bborbe/example",
				Destination: build.DestinationDockerHub,
			}},
			func(context.Context, string, build.Credentials) (bool, error) { return false, nil })
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Handled()).To(BeTrue())
		Expect(result.Reason).To(BeEmpty())
		_, job = jobs.CreateArgsForCall(0)
		Expect(result.JobName).To(Equal(job.Name))

		result, jobs, _, err = runMultiDestinationDispatch(ctx, twoDest,
			[]build.ActiveJob{
				{Name: "a", Service: "bborbe/other1"},
				{Name: "b", Service: "bborbe/other2"},
			},
			func(context.Context, string, build.Credentials) (bool, error) { return false, nil })
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Handled()).To(BeFalse())
		Expect(result.Reason).To(Equal(build.ReasonBuildCapReached))
		Expect(jobs.CreateCallCount()).To(Equal(1))
		_, job = jobs.CreateArgsForCall(0)
		Expect(job.Annotations[build.DestinationAnnotation]).To(Equal("dockerhub"))
		Expect(result.JobName).To(Equal(job.Name))

		result, jobs, _, err = runMultiDestinationDispatch(ctx, twoDest, nil,
			func(context.Context, string, build.Credentials) (bool, error) { return false, nil })
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Handled()).To(BeTrue())
		Expect(result.Reason).To(BeEmpty())
		Expect(jobs.CreateCallCount()).To(Equal(2))
		_, firstJob := jobs.CreateArgsForCall(0)
		Expect(firstJob.Annotations[build.DestinationAnnotation]).To(Equal("dockerhub"))
		Expect(result.JobName).To(Equal(firstJob.Name))
	})
})

var _ = Describe("DestinationAnnotation", func() {
	It("is a valid Kubernetes annotation key", func() {
		errs := validation.ValidateAnnotations(
			map[string]string{build.DestinationAnnotation: string(build.DestinationDockerHub)},
			field.NewPath("metadata", "annotations"),
		)
		Expect(errs).To(BeEmpty())
		Expect(build.DestinationAnnotation).To(Equal("build.benjamin-borbe.de/destination"))
	})
})

var _ = Describe("Request", func() {
	It("renders the full git ref", func() {
		Expect(build.Request{Tag: "v1.2.3"}.Ref()).To(Equal("refs/tags/v1.2.3"))
	})
})

var _ = Describe("ImageRepository", func() {
	var ctx context.Context

	BeforeEach(func() { ctx = context.Background() })

	DescribeTable("resolves each named destination class",
		func(dest build.Destination, expected string) {
			repo, err := build.ImageRepository(ctx, dest, "bborbe/example")
			Expect(err).NotTo(HaveOccurred())
			Expect(repo).To(Equal(expected))
		},
		// The shared schema defines destinations as NAMED CLASSES, never
		// registry URLs, so each one has to resolve to a host here.
		Entry("dockerhub", build.DestinationDockerHub, "docker.io/bborbe/example"),
		Entry("ghcr", build.DestinationGHCR, "ghcr.io/bborbe/example"),
		Entry("internal", build.DestinationInternal,
			"docker.prod.nuke.benjamin-borbe.de:443/bborbe/example"),
	)

	It("rejects an unknown class rather than building to a nonsense path", func() {
		// A typo must fail loudly: treating it as "not opted in" would silently
		// stop building a repo that believes it opted in.
		_, err := build.ImageRepository(ctx, build.Destination("dockerhub-typo"), "bborbe/example")
		Expect(err).To(HaveOccurred())
		Expect(stderrors.Is(err, build.ErrUnknownDestination)).To(BeTrue())
	})
})

var _ = Describe("ImageReference", func() {
	It("appends the tag to a registry without a port", func() {
		Expect(build.ImageReference("docker.io/bborbe/example", "v1.2.3")).
			To(Equal("docker.io/bborbe/example:v1.2.3"))
	})

	It("appends the tag when the registry host carries a port", func() {
		// The in-house registry is host:port, so a colon anywhere in the
		// reference is part of the host. Reading it as a tag would probe the
		// repository instead of the image and build a tagless reference.
		Expect(build.ImageReference(
			"docker.prod.nuke.benjamin-borbe.de:443/bborbe/example", "v1.2.3",
		)).To(Equal("docker.prod.nuke.benjamin-borbe.de:443/bborbe/example:v1.2.3"))
	})

	It("leaves an already-tagged reference alone", func() {
		Expect(build.ImageReference("docker.io/bborbe/example:latest", "v1.2.3")).
			To(Equal("docker.io/bborbe/example:latest"))
	})
})

var _ = Describe("DestinationOutcome", func() {
	DescribeTable("Settled",
		func(outcome build.DestinationOutcome, expected bool) {
			Expect(outcome.Settled()).To(Equal(expected))
		},
		Entry("created Job",
			build.DestinationOutcome{JobName: "build-example-v1-2-3-abc"}, true),
		Entry("image_exists",
			build.DestinationOutcome{Reason: build.ReasonImageExists}, true),
		Entry("job-exists",
			build.DestinationOutcome{Reason: build.ReasonJobExists}, true),
		Entry("registry_unreachable",
			build.DestinationOutcome{Reason: build.ReasonRegistryUnreachable}, false),
		Entry("build_cap_reached",
			build.DestinationOutcome{Reason: build.ReasonBuildCapReached}, false),
		Entry("unrendered_token",
			build.DestinationOutcome{Reason: build.ReasonUnrenderedToken}, false),
		Entry("unknown_destination",
			build.DestinationOutcome{Reason: build.ReasonUnknownDestination}, false),
	)
})

var _ = Describe("Result.Handled", func() {
	It("treats a created Job as handled", func() {
		Expect(build.Result{JobName: "build-example-v1-2-3-20260101-000000-abcd"}.
			Handled()).To(BeTrue())
	})

	It("treats a settled skip as handled", func() {
		for _, r := range []build.Reason{
			build.ReasonNoAutoBuild,
			build.ReasonImageExists,
			build.ReasonJobExists,
		} {
			Expect(build.Result{Reason: r}.Handled()).To(BeTrue(), "reason %s", r)
		}
	})

	It("treats a fault skip and a cap deferral as not handled", func() {
		for _, r := range []build.Reason{
			build.ReasonNoBuildConfig,
			build.ReasonUnknownDestination,
			build.ReasonNoBuildManifest,
			build.ReasonUnrenderedToken,
			build.ReasonRegistryUnreachable,
			build.ReasonBuildCapReached,
		} {
			Expect(build.Result{Reason: r}.Handled()).To(BeFalse(), "reason %s", r)
		}
	})

	It("classifies every reason in AvailableReasons", func() {
		// A new reason defaults to "not handled", which is the safe direction
		// but a silent one: it would retry forever with no test noticing. This
		// pins the set so adding a reason forces a classification.
		settled := map[build.Reason]struct{}{
			build.ReasonNoAutoBuild: {},
			build.ReasonImageExists: {},
			build.ReasonJobExists:   {},
		}
		fault := map[build.Reason]struct{}{
			build.ReasonNoBuildConfig:       {},
			build.ReasonUnknownDestination:  {},
			build.ReasonNoBuildManifest:     {},
			build.ReasonUnrenderedToken:     {},
			build.ReasonRegistryUnreachable: {},
			build.ReasonBuildCapReached:     {},
		}
		Expect(len(settled) + len(fault)).To(Equal(len(build.AvailableReasons)))
		for _, r := range build.AvailableReasons {
			_, isSettled := settled[r]
			_, isFault := fault[r]
			Expect(isSettled || isFault).To(BeTrue(), "unclassified reason %s", r)
			Expect(build.Result{Reason: r}.Handled()).To(Equal(isSettled),
				"Handled disagrees with the classification for %s", r)
		}
	})
})
