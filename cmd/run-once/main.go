// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Command maintainer-watcher-github-release-run-once runs a single GitHub release
// poll cycle then exits. Intended for local smoke-testing against a real repo.
// No HTTP server, no poll loop.
package main

import (
	"context"
	"os"
	"strconv"
	"time"

	"github.com/bborbe/cqrs/base"
	cdb "github.com/bborbe/cqrs/cdb"
	"github.com/bborbe/errors"
	"github.com/bborbe/github-release-watcher/pkg"
	"github.com/bborbe/github-release-watcher/pkg/auth"
	"github.com/bborbe/github-release-watcher/pkg/build"
	"github.com/bborbe/github-release-watcher/pkg/factory"
	"github.com/bborbe/github-release-watcher/pkg/filter"
	libkafka "github.com/bborbe/kafka"
	libkv "github.com/bborbe/kv"
	libsentry "github.com/bborbe/sentry"
	"github.com/bborbe/service"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
	"github.com/prometheus/client_golang/prometheus"
)

func main() {
	app := NewApplication()
	os.Exit(service.Main(context.Background(), app, &app.SentryDSN, &app.SentryProxy))
}

// NewApplication creates an Application with default dependencies.
func NewApplication() *Application {
	return &Application{
		CreateWatcher:     factory.CreateWatcher,
		SeedResultOffsets: pkg.SeedResultConsumerOffsets,
		CreateProducer: func(ctx context.Context, brokers libkafka.Brokers, name string) (libkafka.SyncProducer, error) {
			return libkafka.NewSyncProducerWithName(ctx, brokers, name)
		},
	}
}

type Application struct {
	SentryDSN   string `required:"false" arg:"sentry-dsn"   env:"SENTRY_DSN"   usage:"SentryDSN"    display:"length"`
	SentryProxy string `required:"false" arg:"sentry-proxy" env:"SENTRY_PROXY" usage:"Sentry Proxy"`

	Stage          string           `required:"true"  arg:"stage"               env:"STAGE"               usage:"Deployment stage (dev|prod)"`
	TargetVault    string           `required:"false" arg:"target-vault"        env:"TARGET_VAULT"        usage:"Vault slug stamped on every CreateTaskCommand (matched verbatim against the controller's VAULT_NAME). Empty leaves it unset so the controller's legacy default-vault fallback applies."`
	Owner          string           `required:"true"  arg:"owner"               env:"OWNER"               usage:"GitHub owner / org to scan (e.g. bborbe)"`
	RepoAllowlist  string           `required:"false" arg:"repo-allowlist"      env:"REPO_ALLOWLIST"      usage:"Comma-separated host-qualified repo allowlist (host/owner/repo); empty = allow-all within owner"`
	CursorPath     string           `required:"false" arg:"cursor-path"         env:"CURSOR_PATH"         usage:"Cursor persistence path"                                                                                                                                                                default:"/data/cursor.json"`
	KafkaBrokers   libkafka.Brokers `required:"true"  arg:"kafka-brokers"       env:"KAFKA_BROKERS"       usage:"Comma-separated Kafka broker list"`
	AppID          int64            `required:"false" arg:"app-id"              env:"APP_ID"              usage:"GitHub App ID (preferred auth path)"`
	InstallationID int64            `required:"false" arg:"installation-id"     env:"INSTALLATION_ID"     usage:"GitHub App Installation ID"`
	PEMKey         string           `required:"false" arg:"pem-key"             env:"PEM_KEY"             usage:"GitHub App PEM key (populated from k8s Secret)"                                                                                                                                                                     display:"length"`
	APIBaseURL     string           `required:"false" arg:"api-base-url"        env:"GITHUB_API_BASE_URL" usage:"GitHub API base URL override (empty = https://api.github.com); used to point the watcher at a stub"`
	Cluster        string           `required:"false" arg:"cluster"             env:"CLUSTER"             usage:"Cluster name stamped as the cluster label on github_api_* counters"                                                                                                                     default:"local"`
	// TopicPrefix selects the Kafka topic prefix used for CQRS topic construction
	// (e.g. "develop" / "master"); independent of Stage. Empty means unprefixed topics.
	TopicPrefix       base.TopicPrefix `required:"false" arg:"topic-prefix"        env:"TOPIC_PREFIX"        usage:"Kafka topic prefix for CQRS topic construction"`
	QuotaMinRemaining int              `required:"false" arg:"quota-min-remaining" env:"QUOTA_MIN_REMAINING" usage:"Skip the full-fleet scan cycle when the shared App token's primary remaining is below this threshold (0 disables)."                                                                     default:"2000"`
	ResultWaitTimeout string           `required:"false" arg:"result-wait-timeout" env:"RESULT_WAIT_TIMEOUT" usage:"How long one poll cycle waits for the create-task results of the commands it published before leaving the repo pending for the next cycle"                                              default:"30s"`
	CreateWatcher     WatcherFactory
	CreateProducer    ProducerFactory
	SeedResultOffsets ResultOffsetSeeder
}

// ResultOffsetSeeder seeds the result consumer's offset store with the result
// topic's current high-water marks so the consumer starts at the tail instead
// of replaying the whole result backlog. Matches pkg.SeedResultConsumerOffsets
// so tests can substitute a stub without opening a Kafka connection.
type ResultOffsetSeeder func(
	ctx context.Context,
	saramaClientProvider libkafka.SaramaClientProvider,
	db libkv.DB,
	topicPrefix base.TopicPrefix,
) error

// WatcherFactory creates a Watcher. Matches factory.CreateWatcher's signature
// exactly so tests can substitute a mock-returning closure.
type WatcherFactory func(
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
) pkg.Watcher

// ProducerFactory creates a Kafka sync producer. Matches
// libkafka.NewSyncProducerWithName so tests can stub with a fake producer
// (e.g. sarama mock) without opening a real network connection.
type ProducerFactory func(
	ctx context.Context,
	brokers libkafka.Brokers,
	name string,
) (libkafka.SyncProducer, error)

func (a *Application) Run(ctx context.Context, _ libsentry.Client) error {
	if a.RepoAllowlist == "" {
		return errors.Errorf(
			ctx,
			"REPO_ALLOWLIST must be non-empty: set at least one host/owner/repo entry",
		)
	}
	allowlist := filter.ParseRepoAllowlist(a.RepoAllowlist)
	glog.V(2).Infof("repo-allowlist count=%d", len(allowlist))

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

	syncProducer, err := a.CreateProducer(
		ctx, a.KafkaBrokers, "maintainer-watcher-github-release-run-once",
	)
	if err != nil {
		return errors.Wrap(ctx, err, "create sync producer")
	}
	defer func() {
		if cerr := syncProducer.Close(); cerr != nil {
			glog.Warningf("close kafka sync producer: %v", cerr)
		}
	}()

	metrics := pkg.NewMetrics(prometheus.NewRegistry())
	sender := factory.CreateKafkaSender(syncProducer, a.TopicPrefix)
	staticFilters := factory.CreateStaticFilters(allowlist)

	ghClient := pkg.NewGitHubClient(
		httpClient,
		a.APIBaseURL,
		pkg.NewGitHubAPIRecorder(prometheus.NewRegistry(), pkg.GitHubAPILabels{
			Service:    pkg.GitHubAPIServiceName,
			Credential: strconv.FormatInt(a.AppID, 10),
			Cluster:    a.Cluster,
		}),
		metrics,
	)
	ghClient.SetCachePath(pkg.CachePathFor(a.CursorPath))

	// Result consumer + collector: the watcher awaits the create-task result of
	// each command it publishes so the cursor advances only once the task file
	// exists (record-after-success).
	resultCollector, stopResultConsumer := startResultConsumer(
		ctx, a.KafkaBrokers, a.TopicPrefix, a.SeedResultOffsets,
	)
	resultWaitTimeout, err := parseResultWaitTimeout(ctx, a.ResultWaitTimeout)
	if err != nil {
		return err
	}

	w := a.CreateWatcher(
		ghClient,
		sender,
		a.CursorPath,
		a.Owner,
		staticFilters,
		metrics,
		a.Stage,
		a.TargetVault,
		a.QuotaMinRemaining,
		// run-once is a local smoke test: no cluster, so no build dispatch and
		// a no-op tag backstop.
		nil,
		resultCollector,
		resultWaitTimeout,
	)

	pollErr := w.Poll(ctx, false, "")
	stopResultConsumer()
	if pollErr != nil {
		return errors.Wrap(ctx, pollErr, "poll failed")
	}
	return nil
}

// parseResultWaitTimeout parses RESULT_WAIT_TIMEOUT, defaulting to 30s when empty.
func parseResultWaitTimeout(ctx context.Context, value string) (time.Duration, error) {
	if value == "" {
		return 30 * time.Second, nil
	}
	parsed, err := time.ParseDuration(value)
	if err != nil {
		return 0, errors.Wrapf(ctx, err, "parse result wait timeout %q", value)
	}
	return parsed, nil
}

// startResultConsumer starts the CQRS result consumer that feeds the watcher's
// record-after-success awaiter and returns its collector plus a stop function
// that shuts the consumer down and waits for it to finish. The offset store is
// seeded with the result topic's current high-water marks before the consumer
// starts, so it reads the result of the command this run publishes instead of
// replaying the whole result backlog from OffsetOldest.
func startResultConsumer(
	ctx context.Context,
	brokers libkafka.Brokers,
	topicPrefix base.TopicPrefix,
	seedResultOffsets ResultOffsetSeeder,
) (pkg.ResultCollector, func()) {
	collector := pkg.NewResultCollector(libtime.NewCurrentDateTime())
	saramaClientProvider := libkafka.NewSaramaClientProviderNew(brokers)
	db := pkg.NewMemDB()
	if seedResultOffsets != nil {
		if err := seedResultOffsets(ctx, saramaClientProvider, db, topicPrefix); err != nil {
			glog.Warningf("run-once seed result consumer offsets: %v", err)
		}
	}
	resultConsumer := factory.CreateResultConsumer(
		saramaClientProvider,
		db,
		collector,
		topicPrefix,
	)
	consumerCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- resultConsumer(consumerCtx)
	}()
	return collector, func() {
		stop()
		if err := <-done; err != nil {
			glog.Warningf("run-once result consumer: %v", err)
		}
	}
}
