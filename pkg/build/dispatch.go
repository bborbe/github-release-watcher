// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package build

import (
	"context"
	stderrors "errors"
	"strings"

	"github.com/bborbe/errors"
	"github.com/golang/glog"
	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Trigger names what caused a build dispatch. It is carried on the dispatch
// log line so the two entry points are distinguishable from logs alone: a
// `trigger=webhook` line proves the webhook path fired, `trigger=poll` proves
// the 15m backstop recovered a delivery the webhook missed. A criterion that
// only asks "was a build dispatched" cannot tell those apart, and the backstop
// would silently satisfy the webhook criterion.
type Trigger string

const (
	// TriggerWebhook is a dispatch caused by a signature-verified push delivery.
	TriggerWebhook Trigger = "webhook"
	// TriggerPoll is a dispatch caused by the periodic backstop scan.
	TriggerPoll Trigger = "poll"
)

// TagRefPrefix is the ref prefix GitHub uses for tag pushes. The dispatch log
// line echoes the full ref (`refs/tags/v1.2.3`) so an operator can grep the
// same string the webhook payload carried.
const TagRefPrefix = "refs/tags/"

// Request identifies one build to dispatch: the repo and the bare tag.
type Request struct {
	// Repo is the host-qualified repo key ("owner/name") the watcher uses
	// everywhere else.
	Repo string
	// Tag is the bare tag name ("v1.2.3"), never the full ref.
	Tag string
}

// Validate rejects a request that cannot name a build. An empty repo or tag
// would render a manifest with unsubstituted-looking placeholders and create a
// Job nobody can trace back to a release.
func (r Request) Validate(ctx context.Context) error {
	if r.Repo == "" {
		return errors.Errorf(ctx, "build request missing repo")
	}
	if r.Tag == "" {
		return errors.Errorf(ctx, "build request missing tag for repo=%s", r.Repo)
	}
	// The tag becomes a label VALUE twice over — `app.kubernetes.io/version` in
	// the rendered Job and the same key in the dedupe selector — so a tag git
	// accepts but a label value does not (`v1.0.0+build`) would be rejected by
	// the API server after the whole manifest was built, and one carrying a
	// comma or `=` would silently break the selector and let a second build
	// through. Rejecting here fails once, early, and names the reason.
	if errs := validation.IsValidLabelValue(r.Tag); len(errs) > 0 {
		return errors.Errorf(
			ctx,
			"build request tag %q is not a valid Kubernetes label value repo=%s: %s",
			r.Tag, r.Repo, strings.Join(errs, "; "),
		)
	}
	return nil
}

// Ref returns the full git ref the request's tag corresponds to.
func (r Request) Ref() string {
	return TagRefPrefix + r.Tag
}

// ServicePath returns the owner-qualified service identity for the request.
//
// Owner-qualified on purpose: the canonical template defaults
// __SERVICE_PATH__ to the image basename, which makes two repos sharing a
// basename indistinguishable in the Job annotation the dedupe reads back.
func (r Request) ServicePath() string {
	return r.Repo
}

//counterfeiter:generate -o ../../mocks/build_dispatcher.go --fake-name BuildDispatcher . Dispatcher

// Dispatcher dispatches at most one build per (repo, tag).
//
// Idempotency is a pre-create lookup, not a name collision: Job names are unique
// per run so a legitimate re-run of a still-non-terminal tag is possible at all,
// which means the dedupe has to ask the cluster rather than rely on Create
// failing.
type Dispatcher interface {
	// Dispatch runs the pre-flight gates and, when they pass, creates the
	// build Job. A skip (no auto-build opt-in, no manifest, unrendered token,
	// image already present, registry unreachable, cap reached) is a nil error
	// — the cycle succeeded, it simply built nothing.
	//
	// Callers that persist a per-tag cursor must use DispatchAndReport: this
	// method cannot tell "built" from "skipped", which is how a skipped tag
	// came to be recorded as handled and never retried.
	Dispatch(ctx context.Context, req Request, trigger Trigger) error
	// DispatchAndReport is Dispatch plus what it did, so a caller that writes
	// a cursor can advance it only when the tag is genuinely settled.
	DispatchAndReport(ctx context.Context, req Request, trigger Trigger) (Result, error)
}

//counterfeiter:generate -o ../../mocks/build_manifest_loader.go --fake-name BuildManifestLoader . ManifestLoader

// ManifestLoader returns the raw bytes of a repo's `hack/build-job.yaml` at
// the given tag, or nil when the file does not exist. A nil slice means "this
// repo has not opted into an in-repo build recipe", which is a skip, not an
// error.
type ManifestLoader interface {
	LoadBuildJobManifest(ctx context.Context, repo, tag string) ([]byte, error)
}

//counterfeiter:generate -o ../../mocks/build_job_creator.go --fake-name BuildJobCreator . JobCreator

// JobCreator creates one Job in the cluster.
type JobCreator interface {
	// Create creates the Job. It returns an error satisfying
	// ErrJobAlreadyExists when a Job of that name is already present, which
	// the dispatcher treats as a successful no-op.
	Create(ctx context.Context, job batchv1.Job) error
}

// ErrJobAlreadyExists reports that a Job of the requested name already exists.
var ErrJobAlreadyExists = stderrors.New("build job already exists")

//counterfeiter:generate -o ../../mocks/build_image_checker.go --fake-name BuildImageChecker . ImageChecker

// ImageChecker reports whether an image reference is already published.
//
// The error return is load-bearing: it is what the fail-closed rule is built
// on. An implementation that cannot reach the registry MUST return an error,
// never (false, nil) — "I could not tell" must not read as "it is not there",
// because that is the path that re-pushes an existing tag.
type ImageChecker interface {
	// Exists reports whether the image is published. creds are the credentials
	// the build itself will push with; a zero value probes anonymously.
	Exists(ctx context.Context, imageRef string, creds Credentials) (bool, error)
}

//counterfeiter:generate -o ../../mocks/build_credential_reader.go --fake-name BuildCredentialReader . CredentialReader

// CredentialReader returns the registry credentials a repo's build pushes with,
// read from the same dockerconfigjson secret the rendered Job mounts.
//
// This exists so the pre-flight asks the registry as the same principal the
// build will. An anonymous probe is a different request: it fails on a shared
// cluster egress for reasons that have nothing to do with whether the image is
// there, and the fail-closed rule then turns that into a skipped build.
//
// A missing secret is not an error — it means "no credentials configured", and
// the probe falls back to anonymous, which is the behaviour every caller had
// before this existed.
type CredentialReader interface {
	Credentials(
		ctx context.Context,
		namespace, secretName, imageRef string,
	) (Credentials, error)
}

//counterfeiter:generate -o ../../mocks/build_metrics.go --fake-name BuildMetrics . Metrics

// Metrics is the narrow slice of watcher metrics the dispatcher records.
type Metrics interface {
	// IncFilterSkipped — reason: "image_exists" | "registry_unreachable"
	IncFilterSkipped(reason string)
	// IncBuildDispatched — result: "created" | "exists" | "skipped" | "deferred" | "error"
	IncBuildDispatched(result string)
}

// Deps is the dispatcher's dependency set.
type Deps struct {
	Manifests     ManifestLoader
	Jobs          JobCreator
	Images        ImageChecker
	Credentials   CredentialReader
	Configs       ConfigProvider
	Epochs        CommitEpochProvider
	ActiveJobs    JobLister
	Metrics       Metrics
	Files         FileFetcher
	MaxConcurrent int
}

// NewDispatcher wires the dispatch pipeline.
func NewDispatcher(d Deps) Dispatcher {
	if d.MaxConcurrent <= 0 {
		d.MaxConcurrent = DefaultMaxConcurrentBuilds
	}
	return &dispatcher{deps: d}
}

type dispatcher struct {
	deps Deps
}

// Dispatch implements Dispatcher.
//
// Order matters and mirrors the design record: opt-in gate, manifest, render,
// registry pre-flight, dedupe, cap, create. The registry check sits *after*
// rendering because the image reference it needs is only knowable once the tag
// has been substituted into the repo's own Job spec.
// Result reports what a dispatch did.
//
// It exists because "no error" is not the same as "built": every skip is a nil
// error, so a caller that treats nil as success records a tag as handled that
// never produced an image. That is exactly how `agent-sentry-issue-analyzer`
// lost six release tags (2026-12).
type Result struct {
	// JobName is the created (or already-running) Job's name; empty when no
	// Job was involved.
	JobName string
	// Reason is the skip or defer reason, empty when a Job was created.
	Reason Reason
}

// Handled reports whether the tag's build state is settled, so a caller may
// record it as done and stop retrying.
//
// A fault reason is NOT handled: the tag should have built and did not, and the
// next cycle must retry it. build_cap_reached is not handled either — it is a
// queue, and the tag is still owed a build.
func (r Result) Handled() bool {
	if r.JobName != "" {
		return true
	}
	switch r.Reason {
	case ReasonNoAutoBuild, ReasonImageExists, ReasonJobExists:
		return true
	}
	return false
}

// Reason is the outcome of a dispatch that created no Job. Every value is a
// nil error; only Result.Handled separates "settled" from "still owed a build".
type Reason string

const (
	// ReasonNoAutoBuild means the repo has not opted into automatic builds.
	ReasonNoAutoBuild Reason = "no_auto_build"
	// ReasonNoBuildConfig means the repo's dockerBuild block cannot produce a Job.
	ReasonNoBuildConfig Reason = "no_build_config"
	// ReasonUnknownDestination means the destination class is not resolvable.
	ReasonUnknownDestination Reason = "unknown_destination"
	// ReasonNoBuildManifest means the repo carries no hack/build-job.yaml.
	ReasonNoBuildManifest Reason = "no_build_manifest"
	// ReasonUnrenderedToken means the manifest asked for a value the renderer
	// cannot supply — a template/renderer contract fault, not a finished build.
	ReasonUnrenderedToken Reason = "unrendered_token"
	// ReasonRegistryUnreachable means the pre-flight probe could not ask the
	// registry. Fail closed: the image may or may not exist.
	ReasonRegistryUnreachable Reason = "registry_unreachable"
	// ReasonImageExists means the image is already published at this tag.
	ReasonImageExists Reason = "image_exists"
	// ReasonJobExists means a non-terminal Job for this tag is already running.
	ReasonJobExists Reason = "job-exists"
	// ReasonBuildCapReached means the cluster is at its concurrent-build cap;
	// the next cycle retries.
	ReasonBuildCapReached Reason = "build_cap_reached"
)

// AvailableReasons is the closed set of reasons a dispatch can report.
var AvailableReasons = []Reason{
	ReasonNoAutoBuild,
	ReasonNoBuildConfig,
	ReasonUnknownDestination,
	ReasonNoBuildManifest,
	ReasonUnrenderedToken,
	ReasonRegistryUnreachable,
	ReasonImageExists,
	ReasonJobExists,
	ReasonBuildCapReached,
}

// outcome is the internal step result, threaded from the gates to Dispatch so
// the skip reason survives instead of being swallowed by a bool.
type outcome struct {
	job      batchv1.Job
	imageRef string
	reason   Reason
	proceed  bool
}

func (d *dispatcher) Dispatch(ctx context.Context, req Request, trigger Trigger) error {
	_, err := d.DispatchAndReport(ctx, req, trigger)
	return err
}

func (d *dispatcher) DispatchAndReport(
	ctx context.Context,
	req Request,
	trigger Trigger,
) (Result, error) {
	if err := req.Validate(ctx); err != nil {
		return Result{}, err
	}
	outcomes, err := d.prepare(ctx, req, trigger)
	if err != nil {
		return Result{}, err
	}
	var result Result
	for _, out := range outcomes {
		if out.proceed {
			if err := d.create(ctx, req, out.job, out.imageRef, trigger); err != nil {
				return Result{}, err
			}
			if result.JobName == "" {
				result.JobName = out.job.Name
			}
			continue
		}
		if result.Reason == "" && out.reason != "" {
			result.Reason = out.reason
		}
	}
	return result, nil
}

// prepare runs the gates that decide whether a build should happen at all. It
// returns one outcome per declared destination. Config-level gates return a
// single-element slice; proceed=false on an outcome means a gate legitimately
// said "build nothing" for that destination — a successful cycle, not an error.
func (d *dispatcher) prepare(
	ctx context.Context,
	req Request,
	trigger Trigger,
) ([]outcome, error) {
	cfg, err := d.deps.Configs.Config(ctx, req.Repo)
	if err != nil {
		return nil,
			errors.Wrapf(ctx, err, "resolve build config repo=%s", req.Repo)
	}
	if !cfg.AutoBuild {
		return []outcome{d.skip(req, trigger, ReasonNoAutoBuild)}, nil
	}
	if err := cfg.Validate(ctx); err != nil {
		return []outcome{d.skip(req, trigger, ReasonNoBuildConfig)}, nil
	}

	// The destination is a named class, so it resolves to a registry host
	// before anything renders: the same resolved repository feeds both the
	// Job's image reference and the pre-flight probe, and a mismatch between
	// the two would either build an image nobody pulls or probe a registry that
	// never has it.
	targets, err := cfg.Targets(ctx, req.Repo)
	if err != nil {
		return []outcome{d.skip(req, trigger, ReasonUnknownDestination)}, nil
	}

	raw, err := d.deps.Manifests.LoadBuildJobManifest(ctx, req.Repo, req.Tag)
	if err != nil {
		return nil,
			errors.Wrapf(ctx, err, "load build job manifest repo=%s tag=%s", req.Repo, req.Tag)
	}
	if len(raw) == 0 {
		return []outcome{d.skip(req, trigger, ReasonNoBuildManifest)}, nil
	}

	firstJob, skip, err := d.renderTarget(ctx, raw, req, cfg, targets[0], trigger)
	if err != nil {
		return nil, err
	}
	if skip != nil {
		return []outcome{*skip}, nil
	}

	// Pre-flight probing stays on the primary destination until per-destination
	// probing ships: a hit here returns one outcome and creates no Job at all.
	probe, err := d.preflight(ctx, req, trigger, targets[0])
	if err != nil {
		return nil, err
	}
	if probe != nil {
		return []outcome{*probe}, nil
	}

	return d.admitTargets(ctx, req, trigger, cfg, raw, targets, firstJob)
}

// renderTarget renders one destination's Job. A manifest asking for a value the
// renderer cannot supply is a skip for that destination, not an error.
func (d *dispatcher) renderTarget(
	ctx context.Context,
	raw []byte,
	req Request,
	cfg Config,
	target ResolvedTarget,
	trigger Trigger,
) (batchv1.Job, *outcome, error) {
	job, err := d.render(ctx, raw, req, cfg, target)
	if err != nil {
		if stderrors.Is(err, ErrUnrenderedToken) {
			skip := d.skip(req, trigger, ReasonUnrenderedToken)
			return batchv1.Job{}, &skip, nil
		}
		return batchv1.Job{}, nil, err
	}
	return job, nil, nil
}

// preflight probes the registry for the primary destination. It returns a
// non-nil outcome when the probe decides no build should proceed.
func (d *dispatcher) preflight(
	ctx context.Context,
	req Request,
	trigger Trigger,
	target ResolvedTarget,
) (*outcome, error) {
	imageRef := ImageReference(target.ImageRepository, req.Tag)
	creds, err := d.credentials(ctx, target.PushSecret, imageRef)
	if err != nil {
		return nil, err
	}
	exists, err := d.deps.Images.Exists(ctx, imageRef, creds)
	if err != nil {
		// Fail closed: an unreachable registry must never be read as "the
		// image is absent, build it". Re-pushing an existing tag produces a
		// mutable tag pointing at different content — the exact failure this
		// guard exists to prevent.
		d.deps.Metrics.IncFilterSkipped(string(ReasonRegistryUnreachable))
		glog.Warningf(
			"github-release-watcher build skipped repo=%s ref=%s trigger=%s reason=registry_unreachable image=%s err=%v",
			req.Repo,
			req.Ref(),
			trigger,
			imageRef,
			err,
		)
		out := outcome{reason: ReasonRegistryUnreachable}
		return &out, nil
	}
	if exists {
		d.deps.Metrics.IncFilterSkipped(string(ReasonImageExists))
		glog.V(2).Infof(
			"github-release-watcher build skipped repo=%s ref=%s trigger=%s reason=image_exists image=%s",
			req.Repo, req.Ref(), trigger, imageRef,
		)
		out := outcome{reason: ReasonImageExists}
		return &out, nil
	}
	return nil, nil
}

// admitTargets renders each remaining destination and runs dedupe and cap for
// every destination, using the Job already rendered for the first target.
func (d *dispatcher) admitTargets(
	ctx context.Context,
	req Request,
	trigger Trigger,
	cfg Config,
	raw []byte,
	targets []ResolvedTarget,
	firstJob batchv1.Job,
) ([]outcome, error) {
	outcomes := make([]outcome, 0, len(targets))
	first, err := d.admit(
		ctx, req, trigger, targets[0], firstJob,
		ImageReference(targets[0].ImageRepository, req.Tag),
	)
	if err != nil {
		return nil, err
	}
	outcomes = append(outcomes, first)
	for _, target := range targets[1:] {
		job, skip, err := d.renderTarget(ctx, raw, req, cfg, target, trigger)
		if err != nil {
			return nil, err
		}
		if skip != nil {
			outcomes = append(outcomes, *skip)
			continue
		}
		out, err := d.admit(
			ctx, req, trigger, target, job,
			ImageReference(target.ImageRepository, req.Tag),
		)
		if err != nil {
			return nil, err
		}
		outcomes = append(outcomes, out)
	}
	return outcomes, nil
}

// credentials resolves the registry credentials the build will push with, so
// the pre-flight can ask the registry as the same principal.
//
// No reader and no secret name both mean "probe anonymously" rather than an
// error: a repo without a push secret is not a broken repo, and turning that
// into a dispatch failure would be a new way to skip a build that works today.
func (d *dispatcher) credentials(
	ctx context.Context,
	secretName, imageRef string,
) (Credentials, error) {
	if d.deps.Credentials == nil || secretName == "" {
		return Credentials{}, nil
	}
	creds, err := d.deps.Credentials.Credentials(
		ctx, DefaultBuildNamespace, secretName, imageRef,
	)
	if err != nil {
		return Credentials{}, errors.Wrapf(
			ctx, err, "resolve registry credentials secret=%s", secretName,
		)
	}
	return creds, nil
}

// render assembles the canonical render params and substitutes them.
func (d *dispatcher) render(
	ctx context.Context,
	raw []byte,
	req Request,
	cfg Config,
	target ResolvedTarget,
) (batchv1.Job, error) {
	epoch, err := d.deps.Epochs.CommitEpoch(ctx, req.Repo, req.Ref())
	if err != nil {
		return batchv1.Job{}, errors.Wrapf(
			ctx, err, "resolve commit epoch repo=%s ref=%s", req.Repo, req.Ref(),
		)
	}
	vendorGoImage, err := d.vendorGoImage(ctx, req)
	if err != nil {
		return batchv1.Job{}, err
	}
	job, err := RenderJob(ctx, raw, RenderParams{
		JobName:         NewJobName(req.Repo, req.Tag),
		RepoURL:         RepoURL(req.Repo),
		Ref:             req.Ref(),
		Tag:             req.Tag,
		Dockerfile:      cfg.Dockerfile,
		Image:           target.ImageRepository,
		Push:            true,
		PushSecret:      target.PushSecret,
		DeadlineSeconds: cfg.DeadlineSeconds,
		SourceDateEpoch: epoch,
		ServicePath:     req.ServicePath(),
		ContextPath:     cfg.ContextPath,
		DockerfilePath:  cfg.DockerfilePath,
		VendorGoImage:   vendorGoImage,
	})
	if err != nil {
		return batchv1.Job{}, err
	}
	if job.Annotations == nil {
		job.Annotations = map[string]string{}
	}
	job.Annotations[DestinationAnnotation] = string(target.Destination)
	return job, nil
}

// vendorGoImage derives the golang image the build Job's `vendor` init
// container runs from the go.mod `go` directive at the tag being built. A repo
// with no go.mod (or no directive in it) yields "", leaving the manifest's own
// image line untouched; a missing Files dependency does the same.
func (d *dispatcher) vendorGoImage(ctx context.Context, req Request) (string, error) {
	if d.deps.Files == nil {
		return "", nil
	}
	raw, err := d.deps.Files.GetFileContent(ctx, req.Repo, GoModPath, req.Tag)
	if err != nil {
		return "", errors.Wrapf(
			ctx, err, "read %s repo=%s tag=%s", GoModPath, req.Repo, req.Tag,
		)
	}
	return VendorGoImage(ParseGoVersion(raw)), nil
}

// admit applies the dedupe and the concurrency cap, both of which read the
// cluster rather than the manifest.
func (d *dispatcher) admit(
	ctx context.Context,
	req Request,
	trigger Trigger,
	target ResolvedTarget,
	job batchv1.Job,
	imageRef string,
) (outcome, error) {
	active, err := d.deps.ActiveJobs.ActiveByTag(ctx, req.Tag)
	if err != nil {
		return outcome{},
			errors.Wrapf(ctx, err, "list active build jobs tag=%s", req.Tag)
	}
	for _, a := range active {
		if a.Service != req.ServicePath() {
			continue
		}
		// A pre-change Job has no destination annotation and matches any
		// destination for that tag; a Job annotated for a different destination
		// does not suppress this one.
		if a.Destination != "" && a.Destination != target.Destination {
			continue
		}
		d.deps.Metrics.IncBuildDispatched("exists")
		glog.V(2).Infof(
			"github-release-watcher build dispatched repo=%s ref=%s trigger=%s image=%s job=%s namespace=%s result=job-exists",
			req.Repo, req.Ref(), trigger, imageRef, a.Name, job.Namespace,
		)
		return outcome{reason: ReasonJobExists}, nil
	}
	if len(active) >= d.deps.MaxConcurrent {
		// A queue, not a failure: the tag is not going away, so the next poll
		// cycle retries. Recorded distinctly so an operator can tell a busy
		// cluster from a broken dispatcher.
		d.deps.Metrics.IncBuildDispatched("deferred")
		glog.V(2).Infof(
			"github-release-watcher build deferred repo=%s ref=%s trigger=%s reason=build_cap_reached active=%d cap=%d",
			req.Repo, req.Ref(), trigger, len(active), d.deps.MaxConcurrent,
		)
		return outcome{reason: ReasonBuildCapReached}, nil
	}
	return outcome{job: job, imageRef: imageRef, proceed: true}, nil
}

// skip records a legitimate "build nothing" outcome. It is NOT "handled" — the
// caller decides that from the reason (see Result.Handled).
func (d *dispatcher) skip(
	req Request,
	trigger Trigger,
	reason Reason,
) outcome {
	d.deps.Metrics.IncBuildDispatched("skipped")
	glog.V(2).Infof(
		"github-release-watcher build skipped repo=%s ref=%s trigger=%s reason=%s",
		req.Repo, req.Ref(), trigger, reason,
	)
	return outcome{reason: reason}
}

// create applies the rendered Job.
func (d *dispatcher) create(
	ctx context.Context,
	req Request,
	job batchv1.Job,
	imageRef string,
	trigger Trigger,
) error {
	if err := d.deps.Jobs.Create(ctx, job); err != nil {
		if stderrors.Is(err, ErrJobAlreadyExists) {
			d.deps.Metrics.IncBuildDispatched("exists")
			return nil
		}
		d.deps.Metrics.IncBuildDispatched("error")
		return errors.Wrapf(
			ctx, err, "create build job repo=%s tag=%s job=%s", req.Repo, req.Tag, job.Name,
		)
	}

	d.deps.Metrics.IncBuildDispatched("created")
	glog.V(2).Infof(
		"github-release-watcher build dispatched repo=%s ref=%s trigger=%s image=%s job=%s namespace=%s",
		req.Repo, req.Ref(), trigger, imageRef, job.Name, job.Namespace,
	)
	return nil
}

// ImageReference joins an image repository and a tag.
//
// The tag check looks only at the last path segment. A registry host may carry
// a port — the in-house registry is `docker.prod.nuke.benjamin-borbe.de:443` —
// so a colon anywhere in the reference is part of the host, not a tag, and
// reading it as one would hand the build a tagless reference and the pre-flight
// probe a repository instead of an image.
func ImageReference(image, tag string) string {
	if strings.Contains(image[strings.LastIndex(image, "/")+1:], ":") {
		return image
	}
	return image + ":" + tag
}

// RepoURL returns the clone URL for a repo key.
func RepoURL(repo string) string {
	return "https://github.com/" + repo + ".git"
}

// JobImage returns the image reference of the Job's first container, or "".
func JobImage(job batchv1.Job) string {
	containers := job.Spec.Template.Spec.Containers
	if len(containers) == 0 {
		return ""
	}
	return strings.TrimSpace(containers[0].Image)
}
