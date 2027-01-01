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
	// GitAppID and GitAppInstallationID are the GitHub App identity the
	// mint-token init container authenticates as, read from the watcher's own
	// APP_ID / INSTALLATION_ID configuration. Zero leaves the matching template
	// tokens unreplaced so a mint-template dispatch fails closed.
	GitAppID             int64
	GitAppInstallationID int64
	// BuildkitdGCKeepStorage is the buildkitd --oci-worker-gc-keepstorage value
	// appended to every rendered build Job's BUILDKITD_FLAGS. Empty means
	// DefaultBuildkitdGCKeepStorage.
	BuildkitdGCKeepStorage string
	// BuildkitdVolumeClaims, when set, moves the buildkitd state off the node's
	// root-disk emptyDir onto a per-Job PersistentVolumeClaim on the data
	// volume: the dispatcher creates the claim before the Job and deletes claims
	// whose Job is gone or terminal. Nil keeps the manifest's emptyDir.
	BuildkitdVolumeClaims BuildkitdVolumeClaimManager
}

// NewDispatcher wires the dispatch pipeline.
func NewDispatcher(d Deps) Dispatcher {
	if d.MaxConcurrent <= 0 {
		d.MaxConcurrent = DefaultMaxConcurrentBuilds
	}
	if d.BuildkitdGCKeepStorage == "" {
		d.BuildkitdGCKeepStorage = DefaultBuildkitdGCKeepStorage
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
// DestinationOutcome is one destination's dispatch outcome.
type DestinationOutcome struct {
	// Destination is the destination class this outcome belongs to.
	Destination Destination
	// JobName is the created Job's name; empty when no Job was created.
	JobName string
	// Reason is the skip, defer or fault reason; empty when a Job was created
	// or when a settled outcome carries no fault.
	Reason Reason
}

// Settled reports whether this destination's build state is settled.
func (o DestinationOutcome) Settled() bool {
	return o.JobName != "" || o.Reason == ReasonImageExists || o.Reason == ReasonJobExists
}

// Result reports what a dispatch did.
//
// It exists because "no error" is not the same as "built": every skip is a nil
// error, so a caller that treats nil as success records a tag as handled that
// never produced an image. That is exactly how `agent-sentry-issue-analyzer`
// lost six release tags (2026-12).
type Result struct {
	// JobName is the first created Job's name; empty when no Job was created.
	JobName string
	// Reason is the first fault reason; empty when no destination faulted.
	Reason Reason
	// Outcomes is the per-destination outcome of an aggregate dispatch. Empty
	// for a config-level skip that short-circuited before destinations were
	// resolved.
	Outcomes []DestinationOutcome
}

// Handled reports whether the tag's build state is settled, so a caller may
// record it as done and stop retrying.
//
// An aggregate result is handled iff every DestinationOutcome is settled. A
// config-level no_auto_build skip is handled regardless of destination count;
// no_build_config and the other config faults keep their not-handled
// classification.
//
// A fault reason is NOT handled: the tag should have built and did not, and the
// next cycle must retry it. build_cap_reached is not handled either — it is a
// queue, and the tag is still owed a build.
func (r Result) Handled() bool {
	if len(r.Outcomes) > 0 {
		for _, o := range r.Outcomes {
			if !o.Settled() {
				return false
			}
		}
		return true
	}
	if r.JobName != "" {
		return true
	}
	switch r.Reason {
	case ReasonNoAutoBuild, ReasonImageExists, ReasonJobExists:
		return true
	}
	return false
}

// aggregateResult folds per-destination outcomes into the dispatch Result:
// the first created Job's name and the first fault reason.
func aggregateResult(outcomes []DestinationOutcome) Result {
	result := Result{Outcomes: outcomes}
	for _, o := range outcomes {
		if result.JobName == "" && o.JobName != "" {
			result.JobName = o.JobName
		}
	}
	for _, o := range outcomes {
		if o.Reason != "" && !o.Settled() {
			result.Reason = o.Reason
			break
		}
	}
	return result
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
	return d.prepare(ctx, req, trigger)
}

// prepare runs the gates that decide whether a build should happen at all and
// dispatches each resolved destination. Config-level gates return a Result
// with no Outcomes; otherwise every destination is probed, admitted and
// created independently so one destination's fault does not block the others.
func (d *dispatcher) prepare(
	ctx context.Context,
	req Request,
	trigger Trigger,
) (Result, error) {
	// A buildkitd claim outlives its Job's TTL; sweep the ones whose Job is gone
	// or terminal on every dispatch so the data volume does not accumulate them.
	if d.deps.BuildkitdVolumeClaims != nil {
		if err := d.deps.BuildkitdVolumeClaims.DeleteOrphans(ctx, DefaultBuildNamespace); err != nil {
			glog.V(2).Infof(
				"github-release-watcher buildkitd claim cleanup failed repo=%s: %v", req.Repo, err,
			)
		}
	}
	cfg, err := d.deps.Configs.Config(ctx, req.Repo)
	if err != nil {
		return Result{},
			errors.Wrapf(ctx, err, "resolve build config repo=%s", req.Repo)
	}
	if !cfg.AutoBuild {
		return d.skip(req, trigger, ReasonNoAutoBuild), nil
	}
	if err := cfg.Validate(ctx); err != nil {
		return d.skip(req, trigger, ReasonNoBuildConfig), nil
	}

	// The destination is a named class, so it resolves to a registry host
	// before anything renders: the same resolved repository feeds both the
	// Job's image reference and the pre-flight probe, and a mismatch between
	// the two would either build an image nobody pulls or probe a registry that
	// never has it.
	targets, err := cfg.Targets(ctx, req.Repo)
	if err != nil {
		if stderrors.Is(err, ErrUnknownDestination) {
			return d.skip(req, trigger, ReasonUnknownDestination), nil
		}
		if stderrors.Is(err, ErrBuildNotConfigured) {
			return d.skip(req, trigger, ReasonNoBuildConfig), nil
		}
		return Result{}, errors.Wrapf(ctx, err, "resolve build targets repo=%s", req.Repo)
	}

	raw, err := d.deps.Manifests.LoadBuildJobManifest(ctx, req.Repo, req.Tag)
	if err != nil {
		return Result{},
			errors.Wrapf(ctx, err, "load build job manifest repo=%s tag=%s", req.Repo, req.Tag)
	}
	if len(raw) == 0 {
		return d.skip(req, trigger, ReasonNoBuildManifest), nil
	}

	active, err := d.deps.ActiveJobs.ActiveByTag(ctx, req.Tag)
	if err != nil {
		return Result{},
			errors.Wrapf(ctx, err, "list active build jobs tag=%s", req.Tag)
	}
	activeCount := len(active)
	outcomes := make([]DestinationOutcome, 0, len(targets))
	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			return Result{},
				errors.Wrapf(ctx, err, "dispatch build repo=%s tag=%s", req.Repo, req.Tag)
		}
		out, err := d.dispatchTarget(
			ctx, req, trigger, cfg, raw, target, active, &activeCount,
		)
		if err != nil {
			return Result{}, err
		}
		outcomes = append(outcomes, out)
	}
	return aggregateResult(outcomes), nil
}

// dispatchTarget renders, probes, admits and creates one destination's build.
// A skip, deferral or fault is recorded as that destination's outcome; only
// render, credential and create errors abort the whole dispatch.
func (d *dispatcher) dispatchTarget(
	ctx context.Context,
	req Request,
	trigger Trigger,
	cfg Config,
	raw []byte,
	target ResolvedTarget,
	active []ActiveJob,
	activeCount *int,
) (DestinationOutcome, error) {
	job, err := d.render(ctx, raw, req, cfg, target)
	if err != nil {
		if stderrors.Is(err, ErrUnrenderedToken) {
			d.recordSkip(req, trigger, ReasonUnrenderedToken)
			return DestinationOutcome{
				Destination: target.Destination,
				Reason:      ReasonUnrenderedToken,
			}, nil
		}
		return DestinationOutcome{}, err
	}
	imageRef := ImageReference(target.ImageRepository, req.Tag)
	out, proceed, err := d.preflight(ctx, req, trigger, target, imageRef)
	if err != nil {
		return DestinationOutcome{}, err
	}
	if !proceed {
		return out, nil
	}
	out, proceed = d.admit(req, trigger, target, job, imageRef, active, *activeCount)
	if !proceed {
		return out, nil
	}
	created, err := d.create(ctx, req, job, imageRef, trigger)
	if err != nil {
		return DestinationOutcome{}, err
	}
	if !created {
		return DestinationOutcome{
			Destination: target.Destination,
			Reason:      ReasonJobExists,
		}, nil
	}
	*activeCount++
	return DestinationOutcome{
		Destination: target.Destination,
		JobName:     job.Name,
	}, nil
}

// preflight probes the registry for one destination. It returns proceed=false
// with the destination's outcome when the probe decides no build should
// proceed, and a credential-lookup error aborts the dispatch rather than
// probing anonymously.
func (d *dispatcher) preflight(
	ctx context.Context,
	req Request,
	trigger Trigger,
	target ResolvedTarget,
	imageRef string,
) (DestinationOutcome, bool, error) {
	creds, err := d.credentials(ctx, target.PushSecret, imageRef)
	if err != nil {
		return DestinationOutcome{}, false, err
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
		return DestinationOutcome{
			Destination: target.Destination,
			Reason:      ReasonRegistryUnreachable,
		}, false, nil
	}
	if exists {
		d.deps.Metrics.IncFilterSkipped(string(ReasonImageExists))
		glog.V(2).Infof(
			"github-release-watcher build skipped repo=%s ref=%s trigger=%s reason=image_exists image=%s",
			req.Repo, req.Ref(), trigger, imageRef,
		)
		return DestinationOutcome{
			Destination: target.Destination,
			Reason:      ReasonImageExists,
		}, false, nil
	}
	return DestinationOutcome{}, true, nil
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

// buildkitdClaimName returns the claim name for a dispatch when the claim
// manager is enabled, or "" when the manifest's own emptyDir volume is kept.
func (d *dispatcher) buildkitdClaimName(repo, tag string) string {
	if d.deps.BuildkitdVolumeClaims == nil {
		return ""
	}
	return BuildkitdClaimName(NewJobName(repo, tag))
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
		JobName:                NewJobName(req.Repo, req.Tag),
		BuildkitdVolumeClaim:   d.buildkitdClaimName(req.Repo, req.Tag),
		RepoURL:                RepoURL(req.Repo),
		Ref:                    req.Ref(),
		Tag:                    req.Tag,
		Dockerfile:             cfg.Dockerfile,
		Image:                  target.ImageRepository,
		Push:                   true,
		PushSecret:             target.PushSecret,
		DeadlineSeconds:        cfg.DeadlineSeconds,
		SourceDateEpoch:        epoch,
		ServicePath:            req.ServicePath(),
		ContextPath:            cfg.ContextPath,
		DockerfilePath:         cfg.DockerfilePath,
		VendorGoImage:          vendorGoImage,
		BuildkitdGCKeepStorage: d.deps.BuildkitdGCKeepStorage,
		GitSecret:              cfg.GitSecret,
		MintImage:              cfg.MintImage,
		GitAppID:               d.deps.GitAppID,
		GitAppInstallationID:   d.deps.GitAppInstallationID,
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
// cluster rather than the manifest. It returns proceed=false with the
// destination's settled or deferred outcome when no Job should be created.
func (d *dispatcher) admit(
	req Request,
	trigger Trigger,
	target ResolvedTarget,
	job batchv1.Job,
	imageRef string,
	active []ActiveJob,
	activeCount int,
) (DestinationOutcome, bool) {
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
		return DestinationOutcome{
			Destination: target.Destination,
			Reason:      ReasonJobExists,
		}, false
	}
	if activeCount >= d.deps.MaxConcurrent {
		// A queue, not a failure: the tag is not going away, so the next poll
		// cycle retries. Recorded distinctly so an operator can tell a busy
		// cluster from a broken dispatcher.
		d.deps.Metrics.IncBuildDispatched("deferred")
		glog.V(2).Infof(
			"github-release-watcher build deferred repo=%s ref=%s trigger=%s reason=build_cap_reached active=%d cap=%d",
			req.Repo, req.Ref(), trigger, activeCount, d.deps.MaxConcurrent,
		)
		return DestinationOutcome{
			Destination: target.Destination,
			Reason:      ReasonBuildCapReached,
		}, false
	}
	return DestinationOutcome{}, true
}

// recordSkip records a legitimate "build nothing" outcome. It is NOT
// "handled" — the caller decides that from the reason (see Result.Handled).
func (d *dispatcher) recordSkip(req Request, trigger Trigger, reason Reason) {
	d.deps.Metrics.IncBuildDispatched("skipped")
	glog.V(2).Infof(
		"github-release-watcher build skipped repo=%s ref=%s trigger=%s reason=%s",
		req.Repo, req.Ref(), trigger, reason,
	)
}

// skip records a config-level "build nothing" outcome and returns it as a
// Result with no per-destination Outcomes.
func (d *dispatcher) skip(
	req Request,
	trigger Trigger,
	reason Reason,
) Result {
	d.recordSkip(req, trigger, reason)
	return Result{Reason: reason}
}

// create applies the rendered Job. It reports whether a new Job was created; a
// name collision with an existing Job is a successful no-op.
func (d *dispatcher) create(
	ctx context.Context,
	req Request,
	job batchv1.Job,
	imageRef string,
	trigger Trigger,
) (bool, error) {
	// The claim must exist before the Job is created: a Job whose claim is
	// missing parks in Pending until it is created, and the build would read as
	// a stalled pod instead of a dispatch fault.
	if d.deps.BuildkitdVolumeClaims != nil {
		if err := d.deps.BuildkitdVolumeClaims.Ensure(
			ctx, job.Namespace, BuildkitdClaimName(job.Name),
		); err != nil {
			d.deps.Metrics.IncBuildDispatched("error")
			return false, errors.Wrapf(
				ctx,
				err,
				"ensure buildkitd claim repo=%s tag=%s job=%s",
				req.Repo,
				req.Tag,
				job.Name,
			)
		}
	}
	if err := d.deps.Jobs.Create(ctx, job); err != nil {
		if stderrors.Is(err, ErrJobAlreadyExists) {
			d.deps.Metrics.IncBuildDispatched("exists")
			return false, nil
		}
		d.deps.Metrics.IncBuildDispatched("error")
		return false, errors.Wrapf(
			ctx, err, "create build job repo=%s tag=%s job=%s", req.Repo, req.Tag, job.Name,
		)
	}

	d.deps.Metrics.IncBuildDispatched("created")
	glog.V(2).Infof(
		"github-release-watcher build dispatched repo=%s ref=%s trigger=%s image=%s job=%s namespace=%s",
		req.Repo, req.Ref(), trigger, imageRef, job.Name, job.Namespace,
	)
	return true, nil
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
