// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package command

import (
	"context"

	"github.com/bborbe/cqrs/base"
	cdb "github.com/bborbe/cqrs/cdb"
	"github.com/bborbe/errors"
	"github.com/bborbe/github-release-watcher/pkg"
	"github.com/bborbe/github-release-watcher/pkg/build"
	libkv "github.com/bborbe/kv"
	"github.com/golang/glog"
)

// NewTriggerReleaseCheckCommandExecutor creates a cdb.CommandObjectExecutorTx that
// consumes TriggerReleaseCheckCommand messages and drives the github-release
// watcher: unmarshal → validate → invoke w.Poll(ctx, cmd.Force, cmd.Scope) on
// the shared watcher instance. cmd.Scope narrows the poll to one repo when the
// command came from a webhook push (empty scope = full fleet scan).
//
// Exit-path mapping (per spec 067 § Desired Behavior 4):
//   - malformed payload (MarshalInto fails)    → cdb.ErrCommandObjectSkipped
//   - cmd.Validate(ctx) failure                → cdb.ErrCommandObjectSkipped
//   - w.Poll returns non-nil error             → wrapped error (transient, retried)
//   - w.Poll returns nil                       → nil, nil, nil (success)
//
// SendResultEnabled is false (spec Non-goal: fire-and-forget, no result topic).
// The executor does NOT increment any metrics — the Watcher.Poll call
// already owns IncPollCycle / IncPublished / IncReposScanned / IncFilterSkipped.
// The executor reads cmd.Force and forwards it to Watcher.Poll as the
// skipSHAUnchanged argument (spec 071): a forced cycle runs every
// filter EXCEPT SHAUnchangedFilter, so repos whose head SHA matches
// the cursor are reconsidered exactly once for that cycle. The
// cmd.Scope field is still reserved-unread (spec Non-goal: per-repo
// filter UX is a separate spec).
func NewTriggerReleaseCheckCommandExecutor(
	watcher pkg.Watcher,
	dispatcher build.Dispatcher,
) cdb.CommandObjectExecutorTx {
	return cdb.CommandObjectExecutorTxFunc(
		TriggerReleaseCheckCommandOperation,
		false, // SendResultEnabled = false
		func(ctx context.Context, tx libkv.Tx, commandObject cdb.CommandObject) (*base.EventID, base.Event, error) {
			return runTriggerReleaseCheck(ctx, tx, commandObject, watcher, dispatcher)
		},
	)
}

// runTriggerReleaseCheck is the work-loop for a single TriggerReleaseCheckCommand.
// Splitting it out from the constructor (a) keeps the constructor's
// closure short and (b) makes the function directly testable from
// the package's external _test.go (the constructor returns an interface,
// not a closure).
//
// cmd.Validate is invoked here as defense-in-depth: the sender already
// validates before publishing, but a buggy client that bypasses the
// HTTP handler could otherwise inject garbage. The framework's
// CommandObject.Validate only checks the wrapper (SchemaID + base.Command),
// not the typed payload.
func runTriggerReleaseCheck(
	ctx context.Context,
	_ libkv.Tx,
	commandObject cdb.CommandObject,
	watcher pkg.Watcher,
	dispatcher build.Dispatcher,
) (*base.EventID, base.Event, error) {
	cmd, err := unmarshalAndValidate(ctx, commandObject)
	if err != nil {
		return nil, nil, err
	}
	// A tag push carries the tag, and a tag is the release-to-image trigger
	// ([[Release-to-Kaniko Build Trigger Design]] § Decision 1). The release
	// check still runs below: the tag is what the build path needs, not a
	// replacement for the release-check cycle the same repo may still owe.
	if cmd.Tag != "" {
		if err := dispatcher.Dispatch(
			ctx,
			build.Request{Repo: cmd.Scope, Tag: cmd.Tag},
			build.TriggerWebhook,
		); err != nil {
			return nil, nil, errors.Wrapf(
				ctx, err, "dispatch build repo=%q tag=%q", cmd.Scope, cmd.Tag,
			)
		}
	}
	// PollIfIdle, not Poll: a consumed command must never wait for a running
	// poll cycle. Waiting blocks the command consumer for the whole cycle (66
	// min measured on prod 2026-12-29) and the command's 5-minute expiry then
	// drops every command queued behind it — including the tag dispatch
	// above, which is why the tag was accepted and never built. The running
	// cycle already scans the fleet and its backstop covers a missed tag
	// push, so skipping the command-triggered poll loses nothing.
	ran, err := watcher.PollIfIdle(ctx, cmd.Force, cmd.Scope)
	if err != nil {
		// Transient: rate-limited, GitHub 5xx, cursor read error, etc.
		// Framework emits Failure on the result topic, Kafka redelivers.
		// The Watcher already logged per-cycle state; we just propagate.
		return nil, nil, errors.Wrapf(
			ctx, err, "poll cycle from trigger scope=%q force=%t", cmd.Scope, cmd.Force,
		)
	}
	if !ran {
		glog.V(2).Infof(
			"trigger executor: poll skipped repo=%s tag=%s reason=poll_cycle_running scope=%q force=%t",
			cmd.Scope, cmd.Tag, cmd.Scope, cmd.Force,
		)
		return nil, nil, nil
	}
	glog.V(2).Infof(
		"trigger executor: poll cycle complete scope=%q force=%t",
		cmd.Scope, cmd.Force,
	)
	return nil, nil, nil
}

// unmarshalAndValidate decodes the CommandObject payload into a typed
// TriggerReleaseCheckCommand and runs Validate as defense-in-depth. Any
// failure here is a deliberate, non-retryable skip.
func unmarshalAndValidate(
	ctx context.Context,
	commandObject cdb.CommandObject,
) (TriggerReleaseCheckCommand, error) {
	var cmd TriggerReleaseCheckCommand
	if err := commandObject.Command.Data.MarshalInto(ctx, &cmd); err != nil {
		return cmd, errors.Wrapf(
			ctx,
			cdb.ErrCommandObjectSkipped,
			"malformed TriggerReleaseCheckCommand: %v",
			err,
		)
	}
	if err := cmd.Validate(ctx); err != nil {
		return cmd, errors.Wrapf(
			ctx,
			cdb.ErrCommandObjectSkipped,
			"validate TriggerReleaseCheckCommand: %v",
			err,
		)
	}
	return cmd, nil
}
