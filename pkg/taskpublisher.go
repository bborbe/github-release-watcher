// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	lib "github.com/bborbe/agent"
	task "github.com/bborbe/agent/command/task"
	"github.com/bborbe/cqrs/base"
	cdb "github.com/bborbe/cqrs/cdb"
	cqrsiam "github.com/bborbe/cqrs/iam"
	"github.com/golang/glog"
)

// TaskConfig groups per-task envelope settings (stage routing).
type TaskConfig struct {
	Stage string // "dev" or "prod" — frontmatter `stage`
	// TargetVault routes the CreateTaskCommand to a specific vault controller
	// (matched verbatim against the controller's VAULT_NAME). Empty leaves
	// TargetVault unset, so the controller's legacy default-vault fallback
	// applies — preserving pre-TARGET_VAULT behaviour.
	TargetVault string
}

//counterfeiter:generate -o ../mocks/task_publisher.go --fake-name TaskPublisher . TaskPublisher

// TaskPublisher builds the CreateTaskCommand per [[Agent Task File Contract]] and
// sends it via the supplied command sender. It returns the CQRS request id of
// the published command (for result correlation) and whether the send succeeded.
type TaskPublisher interface {
	PublishCreate(ctx context.Context, release Release) (base.RequestID, bool)
}

// NewTaskPublisher returns a TaskPublisher that wraps the given command object
// sender + metrics.
func NewTaskPublisher(
	sender cdb.CommandObjectSender,
	metrics Metrics,
	cfg TaskConfig,
) TaskPublisher {
	return &taskPublisher{sender: sender, metrics: metrics, cfg: cfg}
}

type taskPublisher struct {
	sender  cdb.CommandObjectSender
	metrics Metrics
	cfg     TaskConfig
}

func (p *taskPublisher) PublishCreate(
	ctx context.Context,
	release Release,
) (base.RequestID, bool) {
	cmd := BuildCreateCommand(release, p.cfg)
	if err := cmd.Validate(ctx); err != nil {
		p.publishFailed(release, cmd, err)
		return "", false
	}
	event, err := base.ParseEvent(ctx, cmd)
	if err != nil {
		p.publishFailed(release, cmd, err)
		return "", false
	}
	// The request id is generated here rather than inside the agent library's
	// CreateCommandSender so the watcher can correlate the CQRS result with
	// this publish and advance the cursor only once the task file exists.
	requestID := base.NewRequestID()
	requestIDCh := make(chan base.RequestID, 1)
	requestIDCh <- requestID
	commandCreator := base.NewCommandCreator(requestIDCh)
	commandObject := cdb.CommandObject{
		Command: commandCreator.NewCommand(
			task.CreateCommandOperation,
			cqrsiam.Initiator("lib"),
			"",
			event,
		),
		SchemaID: lib.TaskV1SchemaID,
	}
	if err := p.sender.SendCommandObject(ctx, commandObject); err != nil {
		p.publishFailed(release, cmd, err)
		return "", false
	}
	glog.V(2).Infof(
		"published CreateTaskCommand repo=%s sha=%s taskID=%s stage=%s requestID=%s",
		release.Repo.Key(),
		release.HeadSHA,
		string(cmd.TaskIdentifier),
		p.cfg.Stage,
		string(requestID),
	)
	p.metrics.IncPublished("create")
	return requestID, true
}

func (p *taskPublisher) publishFailed(
	release Release,
	cmd task.CreateCommand,
	err error,
) {
	glog.Errorf(
		"publish create-task failed repo=%s sha=%s taskID=%s err=%v",
		release.Repo.Key(),
		release.HeadSHA,
		string(cmd.TaskIdentifier),
		err,
	)
	p.metrics.IncPublished("error")
}
