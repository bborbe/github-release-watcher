// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package factory wires concrete dependencies for the maintainer-watcher-github-release binary.
package factory

import (
	"context"
	"time"

	agentlib "github.com/bborbe/agent"
	"github.com/bborbe/cqrs/base"
	"github.com/bborbe/cqrs/cdb"
	cqrsiam "github.com/bborbe/cqrs/iam"
	"github.com/bborbe/github-release-watcher/pkg"
	"github.com/bborbe/github-release-watcher/pkg/build"
	"github.com/bborbe/github-release-watcher/pkg/command"
	"github.com/bborbe/github-release-watcher/pkg/filter"
	"github.com/bborbe/github-release-watcher/pkg/handler"
	libk8s "github.com/bborbe/k8s"
	libkafka "github.com/bborbe/kafka"
	libkv "github.com/bborbe/kv"
	"github.com/bborbe/log"
	"github.com/bborbe/run"
	libtime "github.com/bborbe/time"
	"k8s.io/client-go/kubernetes"

	lib "github.com/bborbe/maintainer"
)

// CreateKafkaSender constructs the create-task command object sender backed by a
// Kafka sync producer. The watcher's TaskPublisher builds the CreateTaskCommand
// object itself so it controls the CQRS request id (for result correlation).
func CreateKafkaSender(
	syncProducer libkafka.SyncProducer,
	topicPrefix base.TopicPrefix,
) cdb.CommandObjectSender {
	return cdb.NewCommandObjectSender(syncProducer, topicPrefix, log.DefaultSamplerFactory)
}

// CreateResultConsumer consumes the task result topic and feeds every result to
// collector, which the watcher awaits to advance the cursor only once the
// create-task result confirms the task file exists (record-after-success).
func CreateResultConsumer(
	saramaClientProvider libkafka.SaramaClientProvider,
	db libkv.DB,
	collector pkg.ResultCollector,
	topicPrefix base.TopicPrefix,
) run.Func {
	return cdb.RunResultConsumerDefault(
		saramaClientProvider,
		db,
		agentlib.TaskV1SchemaID,
		topicPrefix,
		base.ResultHandlerFunc(func(ctx context.Context, result base.Result) error {
			return collector.HandleResult(ctx, result)
		}),
	)
}

// CreateStaticFilters builds the cycle-invariant filter chain (scope +
// empty_unreleased + auto_release gate + fork gate). SHAUnchangedFilter is
// composed in per cycle inside Watcher.Poll because it needs a fresh
// CursorReader.
//
// Shared by main.go and cmd/run-once/main.go so adding a new filter only
// touches one place.
func CreateStaticFilters(allowlist []string) filter.TaskCreationFilter {
	return filter.TaskCreationFilters{
		filter.NewRepoAllowlistFilter(allowlist),
		filter.NewEmptyUnreleasedFilter(),
		filter.NewAutoReleaseFilter(),
		filter.NewForkFilter(),
	}
}

// CreateWatcher wires all dependencies and returns a ready-to-use Watcher.
//
// Pure composition — no I/O. The Kafka sync producer and the HTTP-resolved
// task sender are constructed by main.go (so the caller controls connection
// lifecycle + cleanup). The HTTP client is constructed by pkg/auth before
// this is called. taskCreationFilter is built by CreateStaticFilters.
//
// Reference: watcher/github-pr/pkg/factory/factory.go follows the same
// no-I/O-in-factory pattern.
func CreateWatcher(
	ghClient pkg.GitHubClient,
	sender cdb.CommandObjectSender,
	cursorPath string,
	owner string,
	taskCreationFilter filter.TaskCreationFilter,
	metrics pkg.Metrics,
	stage string,
	targetVault string,
	quotaMinRemaining int,
	dispatcher build.Dispatcher,
	resultAwaiter pkg.PublishResultAwaiter,
	resultWaitTimeout time.Duration,
) pkg.Watcher {
	publisher := pkg.NewTaskPublisher(
		sender,
		metrics,
		pkg.TaskConfig{Stage: stage, TargetVault: targetVault},
	)
	return pkg.NewWatcherWithResultAwaiter(
		ghClient,
		publisher,
		metrics,
		cursorPath,
		owner,
		taskCreationFilter,
		quotaMinRemaining,
		pkg.NewTagBackstop(ghClient, dispatcher),
		resultAwaiter,
		resultWaitTimeout,
	)
}

// CreateTriggerReleaseCheckCommandSender constructs a typed trigger-release-check
// command sender backed by a Kafka sync producer. This is the HTTP-side
// sender: the /trigger handler publishes TriggerReleaseCheckCommand messages
// through it.
//
// CommandCreator and Initiator are built once here and reused across every
// SendCommand call (per cqrs/docs/producing-commands.md "Factory Wiring";
// matches trading/frontend/command's reference impl).
func CreateTriggerReleaseCheckCommandSender(
	ctx context.Context,
	syncProducer libkafka.SyncProducer,
	topicPrefix base.TopicPrefix,
) command.TriggerReleaseCheckCommandSender {
	return command.NewTriggerReleaseCheckCommandSender(
		base.NewCommandCreator(base.RequestIDChannel(ctx)),
		cqrsiam.Initiator("watcher-github-release"),
		cdb.NewCommandObjectSender(syncProducer, topicPrefix, log.DefaultSamplerFactory),
	)
}

// CreateTriggerReleaseCheckHandler wires the thin CQRS handler that publishes a
// TriggerReleaseCheckCommand to Kafka for each /trigger request.
// All poll-cycle work lives in the in-pod command consumer (see
// pkg/command.NewTriggerReleaseCheckCommandExecutor).
func CreateTriggerReleaseCheckHandler(
	sender command.TriggerReleaseCheckCommandSender,
) handler.TriggerReleaseCheckHandler {
	return handler.NewTriggerReleaseCheckHandler(sender)
}

// CreateWebhookHandler wires the thin webhook receiver that publishes a
// TriggerReleaseCheckCommand to Kafka for each signature-verified push
// delivery on /webhook/github-release that touches a release-relevant file
// and passes the per-repo debounce. Filter/trust work stays in the in-pod
// command consumer (shared with /trigger).
func CreateWebhookHandler(
	sender command.TriggerReleaseCheckCommandSender,
	secret string,
	metrics handler.WebhookMetrics,
	clock libtime.CurrentDateTimeGetter,
	minInterval time.Duration,
) handler.WebhookHandler {
	return handler.NewWebhookHandler(
		sender,
		secret,
		metrics,
		clock,
		pkg.NewDebouncer(minInterval, clock),
	)
}

// CreateBuildDispatcher wires the release-tag → build-Job dispatch pipeline.
//
// The GitHub client is shared with the watcher rather than constructed here:
// both read the same repos through the same installation token, and a second
// client would wrap the same http.Client's transport a second time — nesting
// the rate-capturing/logging round tripper and emitting every non-2xx line
// twice, which is exactly the diagnostic the transport exists to provide.
//
// The registry checker deliberately gets NO client and builds its own plain
// one. It must not share the GitHub App client: that client's RoundTripper sets
// `Authorization: token <installation-token>` on every request it forwards, so
// the registry probe's own Basic credential is overwritten and the registry
// answers 401 — which the fail-closed pre-flight then reports as
// `registry_unreachable` for an image that is perfectly reachable. Taking the
// client as a parameter made that mistake available; not taking it makes it
// unavailable.
func CreateBuildDispatcher(
	ghClient pkg.GitHubClient,
	jobDeployer libk8s.JobDeployer,
	clientset kubernetes.Interface,
	metrics pkg.Metrics,
	appID int64,
	installationID int64,
	maxConcurrent int,
	buildkitdGCKeepStorage string,
	buildkitdStatePVC bool,
) build.Dispatcher {
	var buildkitdVolumeClaims build.BuildkitdVolumeClaimManager
	if buildkitdStatePVC {
		buildkitdVolumeClaims = pkg.NewBuildkitdVolumeClaimManager(clientset)
	}
	return build.NewDispatcher(build.Deps{
		Manifests:              pkg.NewBuildManifestLoader(ghClient),
		Jobs:                   pkg.NewBuildJobCreator(jobDeployer),
		Images:                 build.NewRegistryImageChecker(nil),
		Credentials:            pkg.NewBuildCredentialReader(clientset),
		Configs:                build.NewConfigProvider(pkg.NewBuildFileFetcher(ghClient)),
		Epochs:                 pkg.NewBuildCommitEpochProvider(ghClient),
		ActiveJobs:             pkg.NewBuildJobLister(clientset),
		Metrics:                metrics,
		Files:                  pkg.NewBuildFileFetcher(ghClient),
		GitAppID:               appID,
		GitAppInstallationID:   installationID,
		MaxConcurrent:          maxConcurrent,
		BuildkitdGCKeepStorage: buildkitdGCKeepStorage,
		BuildkitdVolumeClaims:  buildkitdVolumeClaims,
	})
}

// CreateCommandConsumer wires a run.Func that consumes TriggerReleaseCheckCommand
// messages from the github-release watcher's request topic and runs them through
// the shared Watcher.Poll(ctx) pipeline.
//
// The function is pure composition: no business logic, no conditionals.
// It uses cdb.RunCommandConsumerTxDefault (auto-wraps the transaction) per
// the go-cqrs/auto-tx-wrapper-no-manual-wrap rule — do NOT manually wrap
// the executor with kv.NewTransactionMiddleware.
func CreateCommandConsumer(
	saramaClientProvider libkafka.SaramaClientProvider,
	syncProducer libkafka.SyncProducer,
	db libkv.DB,
	watcher pkg.Watcher,
	dispatcher build.Dispatcher,
	topicPrefix base.TopicPrefix,
) run.Func {
	executors := cdb.CommandObjectExecutorTxs{
		command.NewTriggerReleaseCheckCommandExecutor(watcher, dispatcher),
	}
	return cdb.RunCommandConsumerTxDefault(
		saramaClientProvider,
		syncProducer,
		db,
		lib.GithubReleaserV1SchemaID,
		topicPrefix,
		false, // ignoreUnsupported
		executors,
	)
}
