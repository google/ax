// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controller

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/ax/internal/apivalidation"
	"github.com/google/ax/internal/substrate"
	"github.com/google/ax/pkg/apis/v1alpha1"
	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// templateDigestBytes is how many bytes of the spec digest go into a
	// per-task ActorTemplate name.
	templateDigestBytes = 4
	// defaultWorkspaceReadyTimeout is how long Resume waits for a freshly
	// resumed actor's runner to finish workspace setup and start the task.
	// Matches atenet-router's 5m default route timeout.
	defaultWorkspaceReadyTimeout = 5 * time.Minute
	workspaceReadyPollInterval   = 500 * time.Millisecond

	defaultServiceDNSCAFile      = "/run/servicedns-ca/trust-bundle.pem"
	defaultPodIdentityBundleFile = "/run/podidentity.podcert.ate.dev/credential-bundle.pem"
	defaultRouterServerName      = "atenet-router.ate-system.svc"
)

// GatewayStore looks up a Gateway resource when lazy workspace snapshot builds
// resolve Workspace.spec.setup.gateway during task creation. Satisfied by
// store.Store.
type GatewayStore interface {
	GetGateway(ctx context.Context, atespace, name string) (*v1alpha1.Gateway, error)
}

// TaskManager provisions, suspends, resumes, and deletes the sandboxed Actors
// that run Tasks on Agent Substrate. ax-server calls it directly; it runs no
// reconcile loop.
type TaskManager struct {
	client     *substrate.Client
	httpClient *http.Client

	// WorkspaceReadyTimeout bounds how long Resume waits for the actor's runner
	// to set up its workspace and start the task. Exceeding this deadline fails
	// the resume with a transient DeadlineExceeded error so retrying Resume can
	// reconnect to the in-progress setup.
	WorkspaceReadyTimeout time.Duration

	// RunnerVolumeImage is a digest-pinned runner volume image
	// (Dockerfile.runner-volume) that task templates mount read-only and run
	// the runner from, so task images do not need the runner baked in. It is
	// part of the template name, so a new digest provisions new templates.
	RunnerVolumeImage string

	// RouterURL is the base URL of atenet-router (no trailing slash), through
	// which a task's runner is reached.
	RouterURL string

	// WorkspaceManager, when configured with pre-warming enabled, resolves warm
	// Workspace snapshot Tags so task actors start from pre-warmed snapshots.
	WorkspaceManager *WorkspaceManager

	// GatewayStore resolves Workspace.spec.setup.gateway if a task profile
	// override triggers a lazy Workspace snapshot build during CreateTask.
	GatewayStore GatewayStore
}

// NewTaskManager creates a new TaskManager.
func NewTaskManager(client *substrate.Client) *TaskManager {
	return &TaskManager{
		client:                client,
		httpClient:            newProbeHTTPClient(),
		WorkspaceReadyTimeout: defaultWorkspaceReadyTimeout,
	}
}

// Client returns the Substrate client used by the TaskManager.
func (m *TaskManager) Client() *substrate.Client {
	return m.client
}

// RouterTLSConfig returns the mTLS configuration for dialing atenet-router
// over HTTPS/gRPC from inside ax-server.
func RouterTLSConfig() *tls.Config {
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: defaultRouterServerName,
		NextProtos: []string{"h2", "http/1.1"},
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			cert, err := tls.LoadX509KeyPair(defaultPodIdentityBundleFile, defaultPodIdentityBundleFile)
			if err != nil {
				return &tls.Certificate{}, nil
			}
			return &cert, nil
		},
	}
	if caBytes, err := os.ReadFile(defaultServiceDNSCAFile); err == nil {
		pool := x509.NewCertPool()
		if pool.AppendCertsFromPEM(caBytes) {
			tlsCfg.RootCAs = pool
		}
	}
	return tlsCfg
}

func newProbeHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = RouterTLSConfig()
	// No fixed client Timeout: blocking push requests are bounded by their
	// request context (e.g. WorkspaceReadyTimeout), while dial and TLS
	// handshake timeouts remain on the cloned DefaultTransport.
	return &http.Client{
		Transport: transport,
	}
}

// ensureSubstrateResources resolves the effective Profile and makes sure the
// task's atespace, ActorTemplate and actor exist on Substrate. It records only
// what AX stores in the task's status: the resolved template name and resolved
// argv. The caller sets the state, and the server reads the rest of the status
// from the actor.
func (m *TaskManager) ensureSubstrateResources(ctx context.Context, task *v1alpha1.Task, ws *v1alpha1.Workspace) error {
	if task.Metadata == nil {
		task.Metadata = &v1alpha1.ObjectMeta{}
	}
	if task.Status == nil {
		task.Status = &v1alpha1.TaskStatus{}
	}
	atespace := task.Metadata.Atespace
	if atespace == "" {
		atespace = v1alpha1.DefaultAtespace
	}
	task.Metadata.Atespace = atespace

	if task.Spec == nil {
		task.Spec = &v1alpha1.TaskSpec{}
	}

	now := time.Now()

	effective := EffectiveProfile(ws.GetSpec().GetProfile(), task.Spec.GetProfile())

	// Resource limits are enforced by the template, so they are checked here as
	// well as at admission: a task must never run without limits it asked for.
	if effective.GetAteTemplate().GetName() == "" {
		if errs := apivalidation.ValidateResources(ctx, effective.GetResources()); len(errs) > 0 {
			return fmt.Errorf("validating resources: %w", errs.ToAggregate())
		}
	}

	// 1. Ensure the Atespace exists in Substrate.
	if err := m.client.EnsureAtespace(ctx, atespace); err != nil {
		return fmt.Errorf("ensuring atespace: %w", err)
	}

	// 2. The actor is always named after the task, so the two can be used
	// interchangeably (for example in the router's ate-target-actor header).
	actorName := task.Metadata.Name

	// 3. Resolve or provision the ActorTemplate for the task.
	templateAtespace, templateName, err := ensureProfileTemplate(ctx, m.client, atespace, effective, m.RunnerVolumeImage)
	if err != nil {
		return fmt.Errorf("ensuring actor template: %w", err)
	}

	// 4. Resolve the warm Workspace snapshot Tag when the bound Workspace has
	// setup steps or a compute profile and snapshot pre-warming is enabled.
	// Tasks mounting a Workspace at a non-default path skip the pre-warmed
	// snapshot so setup runs directly at their target path.
	wsPath := task.GetSpec().WorkspacePath()
	usesDefaultWorkspacePath := wsPath == "" || wsPath == v1alpha1.DefaultWorkspacePath
	var sourceTag string
	if usesDefaultWorkspacePath && ws != nil && needsPrewarmSnapshot(ws.GetSpec()) && m.WorkspaceManager != nil && m.WorkspaceManager.PrewarmEnabled() {
		var setupGW *v1alpha1.Gateway
		if gwName := ws.GetSpec().GetSetup().GetGateway().GetName(); gwName != "" && m.GatewayStore != nil {
			setupGW, _ = m.GatewayStore.GetGateway(ctx, atespace, gwName)
		}
		sourceTag, err = m.WorkspaceManager.EnsureSnapshotTag(ctx, ws, effective, setupGW)
		if err != nil {
			return fmt.Errorf("resolving workspace snapshot tag: %w", err)
		}
	}

	_, err = m.client.EnsureActorFromTag(ctx, atespace, actorName, templateAtespace, templateName, sourceTag)
	if err != nil {
		return fmt.Errorf("ensuring actor: %w", err)
	}

	task.Status.AteTemplate = &v1alpha1.ObjectRef{
		Name:     templateName,
		Atespace: templateAtespace,
	}
	if len(task.Spec.Commands) > 0 && len(task.Status.ResolvedArgv) == 0 {
		task.Status.ResolvedArgv = slices.Clone(task.Spec.Commands)
	}
	if usesDefaultWorkspacePath && m.WorkspaceManager != nil && m.WorkspaceManager.PrewarmEnabled() {
		msg := "Workspace requires no setup"
		if sourceTag != "" {
			msg = fmt.Sprintf("Workspace seeded from snapshot tag %s", sourceTag)
		}
		setCondition(task, v1alpha1.ConditionWorkspaceReady, "True", v1alpha1.ReasonSetupComplete, msg, now)
	}
	return nil
}

// bindGateway ensures the task's actor has an EgressPolicy with the rules of
// the task's bound Gateway. A task without a Gateway gets no policy, and an
// actor that already has a policy keeps it unchanged.
func (m *TaskManager) bindGateway(ctx context.Context, task *v1alpha1.Task, gw *v1alpha1.Gateway) error {
	gwName := task.Spec.GetGateway().GetName()
	if gwName == "" {
		return nil
	}
	atespace, actorName := task.Metadata.Atespace, task.Metadata.Name
	_, err := m.client.GetActorEgressPolicy(ctx, atespace, actorName)
	if status.Code(err) == codes.NotFound {
		err = m.client.EnsureActorEgressPolicy(ctx, atespace, actorName, gw.GetSpec().GetEgress())
	}
	if err != nil {
		return fmt.Errorf("binding gateway %q: %w", gwName, err)
	}
	return nil
}

// Create provisions a new task: it runs ensureSubstrateResources, suspends the
// task's actor, and then runs bindGateway, so the actor is suspended even when
// bindGateway fails. A failure to suspend the actor is returned without
// changing the task's status. Suspend and Resume act on the actor it creates.
func (m *TaskManager) Create(ctx context.Context, task *v1alpha1.Task, ws *v1alpha1.Workspace, gw *v1alpha1.Gateway) error {
	var prevStatus *v1alpha1.TaskStatus
	if task.GetStatus() != nil {
		prevStatus = proto.Clone(task.Status).(*v1alpha1.TaskStatus)
	}
	if err := m.ensureSubstrateResources(ctx, task, ws); err != nil {
		return err
	}
	atespace, actorName := task.Metadata.Atespace, task.Metadata.Name
	slog.Info("suspending actor on Substrate", "actor", actorName)
	if err := m.client.SuspendActor(ctx, atespace, actorName); err != nil {
		task.Status = prevStatus
		return fmt.Errorf("suspending actor: %w", err)
	}
	if err := m.bindGateway(ctx, task, gw); err != nil {
		task.Status.AteTemplate = prevStatus.GetAteTemplate()
		return err
	}
	slog.Info("task successfully created", "name", task.Metadata.Name, "actor", actorName)
	return nil
}

// CreateFromTag provisions a forked task's actor directly from a pinned
// Substrate snapshot Tag using the source task's ActorTemplate, suspends the
// actor, and binds the fork's Gateway (if any). Using the source actor's exact
// ActorTemplate keeps the fork's template aligned with the snapshot Tag even if
// the server's runner volume image has since changed.
func (m *TaskManager) CreateFromTag(ctx context.Context, task *v1alpha1.Task, templateAtespace, templateName, sourceTag string, gw *v1alpha1.Gateway) error {
	if task.Metadata == nil {
		task.Metadata = &v1alpha1.ObjectMeta{}
	}
	if task.Status == nil {
		task.Status = &v1alpha1.TaskStatus{}
	}
	prevStatus := proto.Clone(task.Status).(*v1alpha1.TaskStatus)

	atespace := task.Metadata.Atespace
	if atespace == "" {
		atespace = v1alpha1.DefaultAtespace
	}
	task.Metadata.Atespace = atespace
	if templateAtespace == "" {
		templateAtespace = atespace
	}
	actorName := task.Metadata.Name

	if err := m.client.EnsureAtespace(ctx, atespace); err != nil {
		return fmt.Errorf("ensuring atespace: %w", err)
	}
	if _, err := m.client.EnsureActorFromTag(ctx, atespace, actorName, templateAtespace, templateName, sourceTag); err != nil {
		return fmt.Errorf("ensuring actor from tag: %w", err)
	}
	slog.Info("suspending forked actor on Substrate", "actor", actorName)
	if err := m.client.SuspendActor(ctx, atespace, actorName); err != nil {
		task.Status = prevStatus
		return fmt.Errorf("suspending actor: %w", err)
	}
	task.Status.AteTemplate = &v1alpha1.ObjectRef{
		Name:     templateName,
		Atespace: templateAtespace,
	}
	if len(task.GetSpec().GetCommands()) > 0 && len(task.Status.ResolvedArgv) == 0 {
		task.Status.ResolvedArgv = slices.Clone(task.Spec.Commands)
	}
	setCondition(task, v1alpha1.ConditionWorkspaceReady, "True", v1alpha1.ReasonSetupComplete, fmt.Sprintf("Workspace seeded from fork snapshot tag %s", sourceTag), time.Now())

	if err := m.bindGateway(ctx, task, gw); err != nil {
		task.Status.AteTemplate = prevStatus.GetAteTemplate()
		return err
	}
	slog.Info("forked task successfully created", "name", task.Metadata.Name, "actor", actorName, "sourceTag", sourceTag)
	return nil
}

// ErrActorNotFound reports that a task's actor no longer exists on Substrate.
var ErrActorNotFound = errors.New("the task's actor no longer exists on Substrate; delete the task and create it again")

// Suspend suspends the task's actor. It fails with ErrActorNotFound when the
// actor no longer exists. Unlike Resume, it does not revert a crashed actor.
func (m *TaskManager) Suspend(ctx context.Context, task *v1alpha1.Task) error {
	atespace, actorName := task.Metadata.Atespace, task.Metadata.Name
	slog.Info("suspending actor on Substrate", "actor", actorName)
	err := m.client.SuspendActor(ctx, atespace, actorName)
	if status.Code(err) == codes.NotFound {
		return ErrActorNotFound
	}
	if err != nil {
		return fmt.Errorf("suspending actor: %w", err)
	}
	slog.Info("task successfully suspended", "name", task.Metadata.Name, "actor", actorName)
	return nil
}

// recoverActor reverts the task's actor to its last snapshot when it has
// crashed. It fails with ErrActorNotFound when the actor no longer exists.
func (m *TaskManager) recoverActor(ctx context.Context, atespace, actorName string) error {
	actor, err := m.client.GetActor(ctx, atespace, actorName)
	if status.Code(err) == codes.NotFound {
		return ErrActorNotFound
	}
	if err != nil {
		return fmt.Errorf("reading actor: %w", err)
	}
	if actor.GetStatus().GetState() != ateapipb.ActorState_ACTOR_STATE_CRASHED {
		return nil
	}
	slog.Warn("actor is crashed, reverting it to its last snapshot", "actor", actorName)
	if _, err := m.client.RevertActor(ctx, atespace, actorName); err != nil {
		return fmt.Errorf("reverting crashed actor: %w", err)
	}
	return nil
}

// Resume reverts a crashed actor to its last snapshot, resumes the task's
// actor, and pushes the task to its runner (v1alpha1.RunnerTaskPath), blocking
// up to WorkspaceReadyTimeout for the runner to set up the task's workspace and
// start the task, recording the result in the WorkspaceReady condition. A
// runner that does not finish in time fails with a transient DeadlineExceeded
// error (substrate.IsTransientError): resuming again reconnects to any
// in-progress setup or repeats the push.
func (m *TaskManager) Resume(ctx context.Context, task *v1alpha1.Task, ws *v1alpha1.Workspace) error {
	atespace, actorName := task.Metadata.Atespace, task.Metadata.Name
	if err := m.recoverActor(ctx, atespace, actorName); err != nil {
		return err
	}

	// Resume the Actor to activate container execution.
	slog.Info("resuming actor on Substrate worker", "actor", actorName)
	_, workerIP, err := m.client.ResumeActor(ctx, atespace, actorName)
	if err != nil {
		return fmt.Errorf("resuming actor: %w", err)
	}

	// The actor runs from a template shared by every task with its profile, so
	// the runner learns which task it runs from this push. A runner restored
	// from a memory snapshot already holds the task and replies immediately.
	// Workspace setup happens once per task: after it has completed,
	// WorkspaceReady stays True across suspend/resume cycles.
	workspaceReady := conditionTrue(task, v1alpha1.ConditionWorkspaceReady)
	pushCtx, cancel := context.WithTimeout(ctx, m.WorkspaceReadyTimeout)
	defer cancel()
	var notReadyMsg string
	body, err := taskPushBody(task, ws)
	if err == nil {
		err = pushToRunner(pushCtx, m.httpClient, m.RouterURL, atespace, actorName, v1alpha1.RunnerTaskPath, body, workspaceReadyPollInterval)
	}
	switch {
	case err == nil:
		workspaceReady = true
	case errors.Is(err, errNoRouter):
		slog.Warn("cannot push the task to the runner", "actor", actorName, "error", err)
		notReadyMsg = err.Error()
	case errors.Is(err, errSetupFailed) && workspaceReady:
		// The workspace was set up on an earlier resume, so what failed
		// is starting the task: nothing runs in the resumed actor. The
		// runner's reason is reported without errSetupFailed's text.
		reason := strings.TrimPrefix(err.Error(), errSetupFailed.Error()+": ")
		return errors.New(reason)
	case errors.Is(err, errSetupFailed):
		notReadyMsg = err.Error()
	case errors.Is(pushCtx.Err(), context.Canceled):
		return fmt.Errorf("pushing task to runner at %s canceled: %w", workerIP, err)
	case pushCtx.Err() != nil:
		// The push timed out before the runner finished. err wraps
		// context.DeadlineExceeded, which makes a timeout transient: resuming
		// again reconnects to any in-progress setup or repeats the push.
		return fmt.Errorf("runner at %s did not finish task setup within %s: %w", workerIP, m.WorkspaceReadyTimeout, err)
	default:
		// The runner refused the task (4xx), so it never runs it.
		return fmt.Errorf("pushing task to runner: %w", err)
	}

	// The server derives Ready from the actor's state and WorkspaceReady.
	switch {
	case conditionTrue(task, v1alpha1.ConditionWorkspaceReady):
	case workspaceReady:
		setCondition(task, v1alpha1.ConditionWorkspaceReady, "True", v1alpha1.ReasonSetupComplete, fmt.Sprintf("Workspace setup completed at %s", workerIP), time.Now())
	case errors.Is(err, errSetupFailed):
		setCondition(task, v1alpha1.ConditionWorkspaceReady, "False", v1alpha1.WorkspaceReasonSetupFailed, notReadyMsg, time.Now())
	default:
		setCondition(task, v1alpha1.ConditionWorkspaceReady, "False", v1alpha1.ReasonInitializing, notReadyMsg, time.Now())
	}

	slog.Info("task successfully resumed",
		"name", task.Metadata.Name,
		"actor", actorName,
		"workerIP", workerIP,
		"workspaceReady", workspaceReady,
	)

	return nil
}

// conditionTrue reports whether the task currently has the given condition with status True.
func conditionTrue(task *v1alpha1.Task, condType string) bool {
	if task.Status == nil {
		return false
	}
	for _, c := range task.Status.Conditions {
		if c.Type == condType {
			return c.Status == "True"
		}
	}
	return false
}

// statusErrorMessage returns a clean user-facing error message for status
// conditions and error fields. Wrapped gRPC errors (fmt.Errorf("...: %w", grpcErr))
// have their underlying gRPC status description extracted so the
// "rpc error: code = ... desc = " boilerplate is stripped; non-gRPC errors
// (such as in-sandbox command failures) are returned verbatim.
func statusErrorMessage(err error) string {
	var gs interface{ GRPCStatus() *status.Status }
	if errors.As(err, &gs) {
		if s := gs.GRPCStatus(); s != nil && s.Message() != "" {
			return s.Message()
		}
	}
	return err.Error()
}

func setCondition(task *v1alpha1.Task, condType, status, reason, message string, t time.Time) {
	ts := timestamppb.New(t)
	for i, c := range task.Status.Conditions {
		if c.Type == condType {
			task.Status.Conditions[i].Status = status
			task.Status.Conditions[i].Reason = reason
			task.Status.Conditions[i].Message = message
			task.Status.Conditions[i].UpdateTime = ts
			return
		}
	}
	task.Status.Conditions = append(task.Status.Conditions, &v1alpha1.Condition{
		Type:       condType,
		Status:     status,
		Reason:     reason,
		Message:    message,
		UpdateTime: ts,
	})
}

// taskTemplatePattern matches every ActorTemplate name taskTemplateName can produce
// for the given task, across all spec revisions.
func taskTemplatePattern(taskName string) *regexp.Regexp {
	return regexp.MustCompile(fmt.Sprintf("^%s-tmpl-[0-9a-f]{%d}$", regexp.QuoteMeta(taskName), 2*templateDigestBytes))
}

// Delete cleans up Substrate resources when a Task is deleted: the actor,
// which shares the task's name, then every per-task ActorTemplate provisioned for the task.
func (m *TaskManager) Delete(ctx context.Context, atespace, taskName string) error {
	return m.delete(ctx, atespace, taskName, false)
}

// DeleteTask cleans up Substrate resources for task. If the task runs directly
// from a user-supplied ActorTemplate (rather than a per-task template), template
// cleanup is skipped.
func (m *TaskManager) DeleteTask(ctx context.Context, task *v1alpha1.Task) error {
	if task == nil {
		return nil
	}
	atespace := task.GetMetadata().GetAtespace()
	if atespace == "" {
		atespace = v1alpha1.DefaultAtespace
	}
	taskName := task.GetMetadata().GetName()
	tpl := task.GetStatus().GetAteTemplate().GetName()
	skipTemplates := task.GetSpec().GetProfile().GetAteTemplate().GetName() != "" ||
		task.GetStatus().GetSourceTaskUid() != "" ||
		(tpl != "" && !taskTemplatePattern(taskName).MatchString(tpl))
	return m.delete(ctx, atespace, taskName, skipTemplates)
}

func (m *TaskManager) delete(ctx context.Context, atespace, taskName string, skipTemplates bool) error {
	if atespace == "" {
		atespace = v1alpha1.DefaultAtespace
	}
	slog.Info("deleting Substrate actor for task", "atespace", atespace, "task", taskName)
	if err := m.client.DeleteActor(ctx, atespace, taskName); err != nil {
		return err
	}
	if skipTemplates {
		return nil
	}
	if err := m.deleteTaskTemplates(ctx, atespace, taskName); err != nil {
		slog.Warn("could not clean up actor templates for task", "task", taskName, "error", err)
	}
	return nil
}

// deleteTaskTemplates removes all ActorTemplates belonging to the task. Templates
// accumulate across spec revisions, so this matches by name pattern rather than
// recomputing a single digest. If an actor deletion is still finishing in Substrate,
// template deletion may briefly return Aborted, so we retry with backoff.
func (m *TaskManager) deleteTaskTemplates(ctx context.Context, atespace, taskName string) error {
	templates, err := m.client.ListActorTemplates(ctx, atespace)
	if err != nil {
		return err
	}
	pattern := taskTemplatePattern(taskName)
	var errs []error
	for _, tmpl := range templates {
		name := tmpl.GetMetadata().GetName()
		if !pattern.MatchString(name) {
			continue
		}
		slog.Info("deleting Substrate actor template for task", "atespace", atespace, "task", taskName, "template", name)
		var delErr error
	Retry:
		for attempt := 0; attempt < 5; attempt++ {
			delErr = m.client.DeleteActorTemplate(ctx, atespace, name)
			if delErr == nil || status.Code(delErr) == codes.NotFound {
				delErr = nil
				break
			}
			select {
			case <-ctx.Done():
				delErr = ctx.Err()
				break Retry
			case <-time.After(500 * time.Millisecond):
			}
		}
		if delErr != nil {
			errs = append(errs, delErr)
		}
	}
	return errors.Join(errs...)
}
