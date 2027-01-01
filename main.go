// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Command maintainer-watcher-github-release polls a configured GitHub owner for
// repos with non-empty ## Unreleased in CHANGELOG.md and publishes one
// CreateTaskCommand to Kafka per affected repo so github-releaser-agent picks
// it up automatically.
//
// See [[Build github-release watcher]] for scope + DoD; [[Watcher Writing Guide]]
// for the producer-side contract; [[Agent Task File Contract]] for the
// frontmatter/body shape this watcher emits.
package main

import (
	"context"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/bborbe/cqrs/base"
	"github.com/bborbe/errors"
	"github.com/bborbe/github-release-watcher/pkg"
	"github.com/bborbe/github-release-watcher/pkg/auth"
	"github.com/bborbe/github-release-watcher/pkg/build"
	"github.com/bborbe/github-release-watcher/pkg/factory"
	"github.com/bborbe/github-release-watcher/pkg/filter"
	libhttp "github.com/bborbe/http"
	libk8s "github.com/bborbe/k8s"
	libkafka "github.com/bborbe/kafka"
	"github.com/bborbe/run"
	libsentry "github.com/bborbe/sentry"
	"github.com/bborbe/service"
	libtime "github.com/bborbe/time"
	"github.com/getsentry/sentry-go"
	"github.com/golang/glog"
	"github.com/gorilla/mux"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	lib "github.com/bborbe/maintainer"
)

func main() {
	app := &application{}
	os.Exit(service.Main(context.Background(), app, &app.SentryDSN, &app.SentryProxy))
}

type application struct {
	SentryDSN   string `required:"false" arg:"sentry-dsn"   env:"SENTRY_DSN"   usage:"SentryDSN"    display:"length"`
	SentryProxy string `required:"false" arg:"sentry-proxy" env:"SENTRY_PROXY" usage:"Sentry Proxy"`

	Listen         string           `required:"false" arg:"listen"          env:"LISTEN"              usage:"HTTP listen address (healthz/readiness/metrics)"                                                                                                                                                                                                                               default:":9090"`
	Stage          string           `required:"true"  arg:"stage"           env:"STAGE"               usage:"Deployment stage (dev|prod)"`
	TargetVault    string           `required:"false" arg:"target-vault"    env:"TARGET_VAULT"        usage:"Vault slug stamped on every CreateTaskCommand (matched verbatim against the controller's VAULT_NAME). Empty leaves it unset so the controller's legacy default-vault fallback applies — set this when the target vault is not the controller's legacy default (e.g. 'agent')."`
	Owner          string           `required:"true"  arg:"owner"           env:"OWNER"               usage:"GitHub owner / org to scan (e.g. bborbe)"`
	RepoAllowlist  string           `required:"false" arg:"repo-allowlist"  env:"REPO_ALLOWLIST"      usage:"Comma-separated host-qualified repo allowlist (host/owner/repo); empty = allow-all within owner"`
	PollInterval   string           `required:"false" arg:"poll-interval"   env:"POLL_INTERVAL"       usage:"Poll interval (Go duration)"                                                                                                                                                                                                                                                   default:"10m"`
	RunOnce        bool             `required:"true"  arg:"run-once"        env:"RUN_ONCE"            usage:"run one poll cycle, then exit"                                                                                                                                                                                                                                                 default:"false"`
	CursorPath     string           `required:"false" arg:"cursor-path"     env:"CURSOR_PATH"         usage:"Cursor persistence path (mount a PVC)"                                                                                                                                                                                                                                         default:"/data/cursor.json"`
	KafkaBrokers   libkafka.Brokers `required:"true"  arg:"kafka-brokers"   env:"KAFKA_BROKERS"       usage:"Comma-separated Kafka broker list"`
	AppID          int64            `required:"false" arg:"app-id"          env:"APP_ID"              usage:"GitHub App ID (preferred auth path)"`
	InstallationID int64            `required:"false" arg:"installation-id" env:"INSTALLATION_ID"     usage:"GitHub App Installation ID"`
	PEMKey         string           `required:"false" arg:"pem-key"         env:"PEM_KEY"             usage:"GitHub App PEM key (populated from k8s Secret)"                                                                                                                                                                                                                                                            display:"length"`
	APIBaseURL     string           `required:"false" arg:"api-base-url"    env:"GITHUB_API_BASE_URL" usage:"GitHub API base URL override (empty = https://api.github.com); used to point the watcher at a stub"`
	Cluster        string           `required:"false" arg:"cluster"         env:"CLUSTER"             usage:"Cluster name stamped as the cluster label on github_api_* counters"                                                                                                                                                                                                            default:"nuke"`

	// TopicPrefix selects the Kafka topic prefix used for CQRS topic construction
	// (e.g. "develop" / "master"); independent of Stage, which remains the
	// deployment-stage identifier used for image tags and other non-topic
	// purposes. Empty means unprefixed topics.
	TopicPrefix base.TopicPrefix `required:"false" arg:"topic-prefix" env:"TOPIC_PREFIX" usage:"Kafka topic prefix for CQRS topic construction"`

	WebhookSecret          string `required:"false" arg:"webhook-secret"           env:"WEBHOOK_SECRET"           usage:"GitHub webhook secret for HMAC verification of /webhook/github-release"                                                                                                              display:"length"`
	WebhookMinInterval     string `required:"false" arg:"webhook-min-interval"     env:"WEBHOOK_MIN_INTERVAL"     usage:"Min interval between webhook-triggered release-checks per repo (collapses push storms)"                                                                                                               default:"1m"`
	QuotaMinRemaining      int    `required:"false" arg:"quota-min-remaining"      env:"QUOTA_MIN_REMAINING"      usage:"Skip the full-fleet scan cycle when the shared App token's primary remaining is below this threshold (graceful degradation — webhook scoped checks still run). 0 disables the gate."                  default:"2000"`
	ResultWaitTimeout      string `required:"false" arg:"result-wait-timeout"      env:"RESULT_WAIT_TIMEOUT"      usage:"How long one poll cycle waits for the create-task results of the commands it published before leaving the repo pending for the next cycle"                                                            default:"30s"`
	BuildMaxConcurrent     string `required:"false" arg:"build-max-concurrent"     env:"BUILD_MAX_CONCURRENT"     usage:"Maximum concurrent build Jobs per tag (positive integer; unset or invalid keeps the default of 3)"                                                                                                    default:"3"`
	BuildkitdGCKeepStorage string `required:"false" arg:"buildkitd-gc-keepstorage" env:"BUILDKITD_GC_KEEPSTORAGE" usage:"buildkitd --oci-worker-gc-keepstorage value (Reserved,Free,Maximum in MB) appended to every build Job's BUILDKITD_FLAGS; unset keeps the default"                                                     default:"1024,16384,6144"`
	BuildkitdStatePVC      string `required:"false" arg:"buildkitd-state-pvc"      env:"BUILDKITD_STATE_PVC"      usage:"true puts the buildkitd state on a per-Job local-path PVC (data volume) instead of the root-disk emptyDir; requires the build namespace PVC RBAC"                                                     default:""`
	TriggerHandler         http.Handler
	WebhookHandler         http.Handler
}

//nolint:funlen // wires Run from validated config — extracting any chunk hurts readability without reducing complexity. 82 lines, 2 over the 80-line cap.
func (a *application) Run(ctx context.Context, sentryClient libsentry.Client) error {
	pollInterval, err := time.ParseDuration(a.PollInterval)
	if err != nil {
		return errors.Wrapf(ctx, err, "parse poll interval %q", a.PollInterval)
	}
	webhookMinInterval, err := time.ParseDuration(a.WebhookMinInterval)
	if err != nil {
		return errors.Wrapf(ctx, err, "parse webhook min interval %q", a.WebhookMinInterval)
	}
	resultWaitTimeout, err := time.ParseDuration(a.ResultWaitTimeout)
	if err != nil {
		return errors.Wrapf(ctx, err, "parse result wait timeout %q", a.ResultWaitTimeout)
	}

	allowlist := filter.ParseRepoAllowlist(a.RepoAllowlist)
	if len(allowlist) == 0 {
		glog.V(2).Infof("repo-allowlist count=0 (allow-all within owner=%s)", a.Owner)
	} else {
		glog.V(2).Infof("repo-allowlist count=%d", len(allowlist))
	}

	httpClient, err := auth.ResolveGitHubClient(ctx, auth.Credentials{
		AppID:          a.AppID,
		InstallationID: a.InstallationID,
		PEMKey:         []byte(a.PEMKey),
		BaseURL:        a.APIBaseURL,
	})
	if err != nil {
		return errors.Wrap(ctx, err, "resolve auth")
	}
	defer httpClient.CloseIdleConnections()

	syncProducer, err := libkafka.NewSyncProducerWithName(
		ctx, a.KafkaBrokers, "maintainer-watcher-github-release",
	)
	if err != nil {
		return errors.Wrap(ctx, err, "create sync producer")
	}
	defer func() {
		if cerr := syncProducer.Close(); cerr != nil {
			glog.Warningf("close kafka sync producer: %v", cerr)
		}
	}()

	metrics := pkg.NewMetrics(nil)
	sender := factory.CreateKafkaSender(syncProducer, a.TopicPrefix)
	staticFilters := factory.CreateStaticFilters(allowlist)

	ghClient := pkg.NewGitHubClient(
		httpClient,
		a.APIBaseURL,
		pkg.NewGitHubAPIRecorder(nil, pkg.GitHubAPILabels{
			Service:    pkg.GitHubAPIServiceName,
			Credential: strconv.FormatInt(a.AppID, 10),
			Cluster:    a.Cluster,
		}),
		metrics,
	)
	ghClient.SetCachePath(pkg.CachePathFor(a.CursorPath))

	// Build dispatch: a release-tag push creates a build Job in-cluster. The
	// clientset is resolved from the pod's service account — a failure here is
	// fatal on purpose: a watcher that silently cannot build would accept tag
	// pushes and drop them, which is indistinguishable from "nothing to do".
	clientset, err := libk8s.CreateClientset("")
	if err != nil {
		return errors.Wrap(ctx, err, "create kubernetes clientset")
	}
	dispatcher := factory.CreateBuildDispatcher(
		ghClient,
		libk8s.NewJobDeployer(clientset),
		clientset,
		metrics,
		a.AppID,
		a.InstallationID,
		build.ParseMaxConcurrent(a.BuildMaxConcurrent),
		build.ParseBuildkitdGCKeepStorage(a.BuildkitdGCKeepStorage),
		a.BuildkitdStatePVC == "true",
	)

	// Result consumer + collector: the watcher awaits the create-task result of
	// each command it publishes so the cursor advances only once the task file
	// exists (record-after-success).
	saramaClientProvider := libkafka.NewSaramaClientProviderNew(a.KafkaBrokers)
	db := pkg.NewMemDB()
	// Run-once creates a fresh in-memory offset store, so the result consumer
	// would start at OffsetOldest and read the whole result backlog before
	// reaching the result of the command this run publishes. Seed the store
	// with the current high-water marks before publishing: every result for a
	// command published after this snapshot is read, so no result of the run
	// is skipped.
	if a.RunOnce {
		if err := pkg.SeedResultConsumerOffsets(
			ctx,
			saramaClientProvider,
			db,
			a.TopicPrefix,
		); err != nil {
			return errors.Wrap(ctx, err, "seed result consumer offsets")
		}
	}
	resultCollector := pkg.NewResultCollector(libtime.NewCurrentDateTime())
	resultConsumer := factory.CreateResultConsumer(
		saramaClientProvider,
		db,
		resultCollector,
		a.TopicPrefix,
	)

	w := factory.CreateWatcher(
		ghClient,
		sender,
		a.CursorPath,
		a.Owner,
		staticFilters,
		metrics,
		a.Stage,
		a.TargetVault,
		a.QuotaMinRemaining,
		dispatcher,
		resultCollector,
		resultWaitTimeout,
	)

	poll := func(ctx context.Context) error {
		glog.V(2).Infof("poll cycle start stage=%s", a.Stage)
		// skipSHAUnchanged=false: the interval-driven loop is the canonical
		// dedup-engaged path. A forced cycle reaches Poll through exactly two
		// entry points, both via the /trigger handler's command publish
		// (spec 071): the `?force=true` query param, and a command published
		// with {"force":true} — which is what the github-release-repo-trigger
		// skill's `--force` flag sends. A bare /trigger, and that skill's
		// default `{}` payload, both mean force=false, i.e. the dedup-engaged
		// scan — an operator reading only "force comes from /trigger" would
		// expect otherwise. scope="" = full scan.
		return w.Poll(ctx, false, "")
	}

	if a.RunOnce {
		// One poll cycle only. service.Run is CancelOnFirstFinishWait, so
		// returning here tears the HTTP server and consumers down and the
		// process exits 0 — the shape a Kubernetes Job needs. The HTTP server
		// runs alongside the poll so Prometheus (the chart annotates the pod
		// prometheus.io/scrape) can scrape /metrics — and the per-caller
		// github_api_* counters — while the cycle runs; without it the counters
		// live only in process memory and are lost when the Job exits. A
		// failure is reported to Sentry and then returned, so the Job fails
		// with its reason recorded rather than only an exit code; this
		// deliberately does not go through pollLoop, which would loop instead
		// of returning.
		glog.V(2).Infof("run-once enabled => single poll cycle")
		serverCtx, stopServer := context.WithCancel(ctx)
		serverDone := make(chan error, 1)
		go func() {
			serverDone <- a.createHTTPServer()(serverCtx)
		}()
		consumerCtx, stopConsumer := context.WithCancel(ctx)
		consumerDone := make(chan error, 1)
		go func() {
			consumerDone <- resultConsumer(consumerCtx)
		}()
		pollErr := poll(ctx)
		stopConsumer()
		if err := <-consumerDone; err != nil {
			glog.Warningf("run-once result consumer: %v", err)
		}
		stopServer()
		if err := <-serverDone; err != nil {
			glog.Warningf("run-once http server: %v", err)
		}
		if pollErr != nil {
			sentryClient.CaptureException(
				pollErr,
				&sentry.EventHint{
					Context:           ctx,
					OriginalException: pollErr,
				},
				sentry.NewScope(),
			)
			return pollErr
		}
		return nil
	}

	// HTTP-side sender backs the /trigger handler.
	triggerReleaseCheckSender := factory.CreateTriggerReleaseCheckCommandSender(
		ctx,
		syncProducer,
		a.TopicPrefix,
	)
	triggerHandler := factory.CreateTriggerReleaseCheckHandler(triggerReleaseCheckSender)
	a.TriggerHandler = libhttp.NewJSONErrorHandler(triggerHandler)

	// Webhook receiver reuses the same sender: every signature-verified push
	// delivery publishes a TriggerReleaseCheckCommand, so the in-pod consumer
	// (fetch → filter → release-check → CreateTaskCommand) applies unchanged.
	webhookHandler := factory.CreateWebhookHandler(
		triggerReleaseCheckSender,
		a.WebhookSecret,
		metrics,
		libtime.NewCurrentDateTime(),
		webhookMinInterval,
	)
	a.WebhookHandler = libhttp.NewJSONErrorHandler(webhookHandler)

	// In-pod command consumer: third run.Func alongside poll + HTTP.
	// session-scoped offset store — replays the request topic from OffsetOldest
	// on pod restart; safe because the downstream CreateTaskCommand is idempotent
	// via the derived task_id.
	commandConsumer := factory.CreateCommandConsumer(
		saramaClientProvider,
		syncProducer,
		db,
		w, // shared with the poll-interval loop
		dispatcher,
		a.TopicPrefix,
	)

	glog.V(2).Infof(
		"maintainer-watcher-github-release starting stage=%s owner=%s interval=%s listen=%s schema=%s",
		a.Stage, a.Owner, a.PollInterval, a.Listen, lib.GithubReleaserV1SchemaID,
	)

	// Order: poll → HTTP → command consumer (spec 067 AC 9: three run.Funcs),
	// plus the result consumer that feeds the record-after-success awaiter.
	return run.CancelOnFirstFinish(ctx,
		a.pollLoop(poll, pollInterval),
		a.createHTTPServer(),
		commandConsumer,
		resultConsumer,
	)
}

// createHTTPServer serves the mandatory triple (/healthz, /readiness, /metrics)
// per coding-guidelines/go-k8s-binary-conventions.md plus /trigger, which
// publishes a TriggerReleaseCheckCommand to Kafka for in-pod consumption by
// the command consumer (see factory.CreateCommandConsumer). /trigger and
// /webhook/github-release are registered only when their handlers are wired;
// in run-once mode they are not, and the server serves the metrics triple for
// the duration of the poll cycle.
func (a *application) createHTTPServer() run.Func {
	return func(ctx context.Context) error {
		router := mux.NewRouter()
		router.Path("/healthz").Handler(libhttp.NewPrintHandler("OK"))
		router.Path("/readiness").Handler(libhttp.NewPrintHandler("OK"))
		router.Path("/metrics").Handler(promhttp.Handler())
		if a.TriggerHandler != nil {
			router.Path("/trigger").Handler(a.TriggerHandler)
		}
		if a.WebhookHandler != nil {
			router.Path("/webhook/github-release").Handler(a.WebhookHandler)
		}
		router.Path("/resetcursor/{repo:.+}").
			Handler(libhttp.NewDangerousHandlerWrapper(pkg.NewResetCursorHandler(a.CursorPath)))
		router.Path("/setcursor/{repo:.+}").
			Handler(libhttp.NewDangerousHandlerWrapper(pkg.NewSetCursorHandler(a.CursorPath)))
		glog.V(2).Infof("http server listening on %s", a.Listen)
		return libhttp.NewServer(a.Listen, router).Run(ctx)
	}
}

func (a *application) pollLoop(poll run.Func, interval time.Duration) run.Func {
	return func(ctx context.Context) error {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		// Fire one cycle immediately on start, then on each tick.
		if err := poll(ctx); err != nil {
			glog.Errorf("initial poll: %v", err)
		}
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ticker.C:
				if err := poll(ctx); err != nil {
					glog.Errorf("poll: %v", err)
				}
			}
		}
	}
}
