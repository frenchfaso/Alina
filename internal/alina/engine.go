package alina

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Approval struct {
	ID      string    `json:"id"`
	Action  Action    `json:"action"`
	Expires time.Time `json:"expires"`
}
type Job struct {
	ParentID        string       `json:"parent_id,omitempty"`
	Model           string       `json:"model,omitempty"`
	Reasoning       string       `json:"reasoning,omitempty"`
	Continuation    string       `json:"continuation,omitempty"`
	ServiceNotice   string       `json:"service_notice,omitempty"`
	ID              string       `json:"id"`
	Session         string       `json:"session"`
	Owner           string       `json:"owner"`
	Kind            string       `json:"kind,omitempty"`
	Input           string       `json:"input"`
	Status          string       `json:"status"`
	Silent          bool         `json:"silent,omitempty"`
	Skipped         bool         `json:"skipped,omitempty"`
	Partial         bool         `json:"partial,omitempty"`
	Output          string       `json:"output,omitempty"`
	Error           string       `json:"error,omitempty"`
	Activity        string       `json:"activity,omitempty"`
	Approval        *Approval    `json:"approval,omitempty"`
	Created         time.Time    `json:"created"`
	Usage           TokenUsage   `json:"usage"`
	Attachments     []Attachment `json:"attachments,omitempty"`
	OutputFiles     []Attachment `json:"output_files,omitempty"`
	PendingSteering int          `json:"pending_steering,omitempty"`
	RetryCount      int          `json:"retry_count,omitempty"`
	RetryAtMS       int64        `json:"retry_at_ms,omitempty"`
}
type runningJob struct {
	model             *catalogModel
	delegates         map[string]*runningJob
	delegateDelivered map[string]bool
	Job
	ctx         context.Context
	workCtx     context.Context // Workers reserve the last minute for a report.
	finishing   bool
	cancel      context.CancelFunc
	decision    chan string
	done        chan struct{}
	after       <-chan struct{}
	commentary  string // User-facing intermediate text, never private reasoning.
	accepting   bool
	steerSignal chan struct{}
}

func (j *runningJob) operationContext() context.Context {
	if j.workCtx != nil && !j.finishing {
		return j.workCtx
	}
	return j.ctx
}

type Engine struct {
	catalog       reasoningCatalog
	calendar      calendarState
	delegateSlots chan struct{}
	restartMu     sync.Mutex
	restarting    atomic.Bool
	providerDown  atomic.Bool
	managed       bool
	Events        *EventLog
	Scope         string
	AdminDir      string
	global        *Engine
	scopes        map[string]*Engine
	mu            sync.Mutex
	Dir           string
	Config        Config
	Model         Model
	Search        *Search
	Permissions   *Permissions
	jobs          map[string]*runningJob
	jobChanged    *wakeSignal
	gate          *modelGate
	background    sync.Mutex
	fileMu        *sync.Mutex
	sessionTail   map[string]<-chan struct{}
	inFlight      int // Includes cancelled turns still holding a place in the queue.
	Memory        *Memory
	Scheduler     *Scheduler
	ctx           context.Context
	cancel        context.CancelFunc
	wg            sync.WaitGroup
}

func newEngine(dir, adminDir string, c Config, m Model, s *Search, global *Engine, events ...*EventLog) (*Engine, error) {
	p, e := NewPermissions(dir)
	if e != nil {
		return nil, e
	}
	ctx, cancel := context.WithCancel(context.Background())
	en := &Engine{Dir: dir, Config: c, Model: m, Search: s, Permissions: p, jobs: map[string]*runningJob{}, sessionTail: map[string]<-chan struct{}{}, ctx: ctx, cancel: cancel}
	en.AdminDir = adminDir
	en.global = global
	en.jobChanged, en.gate, en.fileMu = &wakeSignal{}, &modelGate{}, &sync.Mutex{}
	if global == nil {
		en.global = en
		en.delegateSlots = make(chan struct{}, maxActiveDelegates)
	} else {
		en.jobChanged, en.gate, en.fileMu = global.jobChanged, global.gate, global.fileMu
	}
	if len(events) > 0 {
		en.Events = events[0]
	}
	if provider, ok := m.(*Provider); ok {
		copy := *provider
		copy.Workspace = en.Workspace()
		if global == nil && dir != adminDir {
			copy.Workspace = adminDir
		}
		en.Model = &copy
	}
	en.Memory, e = OpenMemory(dir, c, adminDir)
	if e != nil {
		cancel()
		return nil, e
	}
	en.Memory.Events = en.Events
	if global != nil {
		en.Memory.soulOwner = global.Memory
	}
	if e = en.loadJobs(); e != nil {
		en.Memory.DB.Close()
		cancel()
		return nil, e
	}
	en.Scheduler, e = NewScheduler(dir, en)
	if e != nil {
		en.Memory.DB.Close()
		cancel()
		return nil, e
	}
	if err := en.initWorkspace(); err != nil {
		en.Memory.DB.Close()
		cancel()
		return nil, err
	}
	return en, nil
}
func (e *Engine) Close() {
	for _, engine := range e.engines() {
		engine.mu.Lock()
		engine.cancel()
		engine.mu.Unlock()
	}
	e.wg.Wait()
	for _, child := range e.scopes {
		child.Close()
	}
	if e.Memory != nil {
		e.Memory.Render(time.Now())
		e.Memory.DB.Close()
	}
}
func (e *Engine) SubmitKey(session, owner, input, key string) (Job, error) {
	return e.submit(session, owner, input, key, "chat")
}
func (e *Engine) submit(session, owner, input, key, kind string, attachments ...Attachment) (Job, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.submitLocked(session, owner, input, key, kind, "", "", attachments...)
}

// Caller holds mu, including interactive routing and resume recovery.
func (e *Engine) submitLocked(session, owner, input, key, kind, resumeFrom, serviceNotice string, attachments ...Attachment) (Job, error) {
	attachments = append([]Attachment(nil), attachments...)
	if !safeID(session) || len(input) == 0 || len(input) > 32000 {
		return Job{}, errors.New("invalid session or message (1-32000 bytes)")
	}
	if e.global.restarting.Load() {
		return Job{}, errHarnessRestarting
	}
	if e.ctx.Err() != nil {
		return Job{}, errors.New("service shutting down")
	}
	if key == "" {
		key = randomID()
	}
	if !safeID(key) {
		return Job{}, errors.New("invalid request ID")
	}
	var steeringID string
	if err := e.Memory.DB.QueryRow("SELECT id FROM steering WHERE id=?", key).Scan(&steeringID); err == nil {
		return Job{}, errors.New("request ID already used for steering")
	} else if !errors.Is(err, sql.ErrNoRows) {
		return Job{}, err
	}
	if old, ok := e.getLocked(key); ok {
		if old.Owner != owner || old.Input != input || old.Session != session || old.Kind != "" && old.Kind != kind || jsonText(old.Attachments) != jsonText(attachments) {
			return Job{}, errors.New("request ID conflict")
		}
		return cloneJob(old), nil
	}
	return e.startJobLocked(Job{ID: key, Session: session, Owner: owner, Kind: kind, Input: input, ServiceNotice: serviceNotice, Attachments: attachments, Created: time.Now().UTC()}, resumeFrom)
}

func (e *Engine) startJobLocked(job Job, resumeFrom string) (Job, error) {
	if e.inFlight >= 16 {
		return Job{}, errors.New("job queue full")
	}
	ctx, cancel := context.WithCancel(e.ctx)
	if job.Kind == "initiative" {
		cancel()
		ctx, cancel = context.WithTimeout(e.ctx, time.Duration(e.Config.Autonomy.Minutes)*time.Minute)
	}
	if job.Kind == "dream" {
		cancel()
		ctx, cancel = context.WithTimeout(e.ctx, 10*time.Minute)
	}
	job.Status = "queued"
	j := &runningJob{Job: job, ctx: ctx, cancel: cancel, decision: make(chan string, 1), done: make(chan struct{}), after: e.sessionTail[job.Session], accepting: job.RetryCount == 0, steerSignal: make(chan struct{}, 1)}
	if err := e.persistSubmission(j, resumeFrom); err != nil {
		cancel()
		return Job{}, err
	}
	e.Events.emit("job.queued", nil, "job_id", j.ID, "kind", j.Kind)
	e.jobs[j.ID] = j
	e.sessionTail[j.Session] = j.done
	e.inFlight++
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		defer func() {
			e.mu.Lock()
			defer e.mu.Unlock()
			close(j.done)
			e.inFlight--
			e.jobChanged.wake()
			if e.sessionTail[j.Session] == j.done {
				delete(e.sessionTail, j.Session)
			}
		}()
		if j.after != nil {
			select {
			case <-j.after:
			case <-j.ctx.Done():
				e.finish(j, "", j.ctx.Err())
				// Cancellation finishes the job, but must not release its
				// successors before the earlier turn has released the transcript.
				<-j.after
				return
			}
		}
		e.run(j)
	}()
	return cloneJob(j.Job), nil
}
func cloneJob(j Job) Job {
	j.Attachments = append([]Attachment(nil), j.Attachments...)
	j.OutputFiles = append([]Attachment(nil), j.OutputFiles...)
	if j.Approval != nil {
		a := *j.Approval
		j.Approval = &a
	}
	return j
}
func (e *Engine) Resume(id, owner string) (Job, error) {
	return e.resumeKey(id, owner, "")
}

// Telegram retries the same update after failed acknowledgement delivery.
// Retain its request ID so resuming cannot replay work on those retries.
func (e *Engine) resumeKey(id, owner, key string) (Job, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	old, ok := e.getLocked(id)
	if !ok || owner != "" && old.Owner != owner {
		return Job{}, errors.New("job not found")
	}
	if old.Kind == "delegate" {
		return Job{}, errors.New("delegated tasks are bounded; start a new delegation with the needed findings instead of resuming")
	}
	if !terminalStatus(old.Status) {
		return Job{}, errors.New("cancel or finish the active job before resuming")
	}
	if old.Kind == "dream" || old.Kind == "reindex" {
		return e.submitLocked(old.Session, old.Owner, old.Input, key, old.Kind, "", "")
	}
	return e.submitLocked(old.Session, old.Owner, "Resume job "+old.ID+". Original intention: "+truncate(old.Input, 20000)+"\nPrevious outcome: "+old.Status+" "+truncate(old.Error, 2000)+"\nRead the session checkpoint and verify the device's current state before taking another action. Tool calls without recorded results have unknown outcomes; do not blindly repeat them.", key, old.Kind, old.ID, "", old.Attachments...)
}
func (e *Engine) Cancel(id, owner string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	j, ok := e.jobs[id]
	if !ok || owner != "" && owner != j.Owner {
		if waiting, found := e.getLocked(id); found && waiting.Status == jobRetryWait && (owner == "" || waiting.Owner == owner) {
			return e.persist(&runningJob{Job: cancelWaitingRetry(waiting)})
		}
		return errors.New("job not found")
	}
	if j.cancel == nil {
		return errors.New("job is not active")
	}
	j.cancel()
	return nil
}
func (e *Engine) Approve(id, approvalID, scope, owner string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	j, ok := e.jobs[id]
	if !ok || owner != "" && owner != j.Owner {
		return errors.New("job not found")
	}
	if j.Status != "approval" || j.Approval == nil || j.Approval.ID != approvalID || time.Now().After(j.Approval.Expires) || j.ctx.Err() != nil || j.PendingSteering > 0 {
		return errors.New("approval expired or no longer pending")
	}
	if scope != "deny" && scope != "once" && scope != "restart" && scope != "always" {
		return errors.New("invalid approval scope")
	}
	previousApproval := j.Approval
	j.Status = "running"
	j.Approval = nil
	if err := e.persist(j); err != nil {
		j.Status = "approval"
		j.Approval = previousApproval
		return err
	}
	if scope != "deny" {
		if err := e.Permissions.Add(previousApproval.Action, scope); err != nil {
			j.Status, j.Approval = "approval", previousApproval
			return errors.Join(err, e.persist(j))
		}
	}
	e.Events.emit("approval.decided", nil, "job_id", j.ID, "approval_id", approvalID, "scope", scope)
	j.decision <- scope
	return nil
}
func (e *Engine) allow(j *runningJob, a Action) error {
	if j.ctx.Err() != nil {
		return j.ctx.Err()
	}
	if a.Reason == "" || e.Permissions.Has(a) {
		return nil
	}
	e.mu.Lock()
	if j.PendingSteering > 0 {
		e.mu.Unlock()
		return errors.New("operation skipped: user steering is pending")
	}
	// Each approval owns its channel: a late decision can never approve the
	// next operation if timeout/cancellation wins this select.
	decision := make(chan string, 1)
	j.decision = decision
	j.Status = "approval"
	j.commentary = ""
	j.Approval = &Approval{ID: randomID(), Action: a, Expires: time.Now().Add(15 * time.Minute)}
	err := e.persist(j)
	approvalID := j.Approval.ID
	e.mu.Unlock()
	if err != nil {
		return err
	}
	e.Events.emit("approval.requested", nil, "job_id", j.ID, "approval_id", approvalID)
	select {
	case <-j.ctx.Done():
		return j.ctx.Err()
	case <-j.steerSignal:
		e.mu.Lock()
		j.Status, j.Approval = "running", nil
		err := e.persist(j)
		e.mu.Unlock()
		if err != nil {
			return err
		}
		return errors.New("operation skipped: user steering superseded the pending approval")
	case <-time.After(15 * time.Minute):
		e.mu.Lock()
		j.Status = "running"
		j.Approval = nil
		err := e.persist(j)
		e.mu.Unlock()
		if err != nil {
			return err
		}
		return errors.New("approval timed out")
	case scope := <-decision:
		if err := j.ctx.Err(); err != nil {
			return err
		}
		if scope == "deny" {
			return errors.New("operation denied by user")
		}
		if e.hasSteering(j) {
			return errors.New("operation skipped: user steering is pending")
		}
		return nil
	}
}
func (e *Engine) activity(j *runningJob, text string) { e.mu.Lock(); j.Activity = text; e.mu.Unlock() }
func (e *Engine) commentary(j *runningJob, text string) {
	if (j.Kind != "chat" && j.Kind != "") || strings.TrimSpace(text) == "" {
		return
	}
	e.mu.Lock()
	j.commentary = e.Memory.redact(truncate(strings.TrimSpace(text), 3000))
	e.mu.Unlock()
	e.jobChanged.wake()
}
func (e *Engine) finish(j *runningJob, output string, err error) {
	if j.Kind == "delegate" {
		output = truncate(output, 4000)
		if err != nil && output == "" {
			output = "Task incomplete. Inspect the saved trace before retrying; tool side effects may have occurred."
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if output == "" {
		output = j.ServiceNotice
	}
	j.Output = output
	j.accepting = false
	j.Approval = nil
	j.Status = "completed"
	if err != nil {
		j.Status = "failed"
		j.Error = err.Error()
	}
	if j.ctx.Err() != nil {
		j.Status = "cancelled"
		j.Error = j.ctx.Err().Error()
	}
	if j.Status == "failed" && output == "" && retryableJobError(err) && e.canRetryJob(j.Job) && j.RetryCount < len(jobRetryDelays) {
		j.Status = jobRetryWait
		j.Activity = "Waiting for retry"
		j.RetryAtMS = time.Now().Add(jobRetryDelays[j.RetryCount]).UnixMilli()
	}
	persisted := true
	if er := e.persist(j); er != nil {
		persisted = false
		j.Status = "failed"
		j.Error = "cannot persist job: " + er.Error()
		e.Events.emit("job.persist_failed", er, "job_id", j.ID)
	}
	e.Events.emit("job.finished", err, "job_id", j.ID, "kind", j.Kind, "status", j.Status, "partial", j.Partial, "silent", j.Silent, "elapsed_ms", time.Since(j.Created).Milliseconds(), "usage", j.Usage)
	j.cancel()
	j.cancel = nil
	if persisted {
		delete(e.jobs, j.ID)
	}
}
func (e *Engine) run(j *runningJob) {
	if j.ctx.Err() != nil {
		e.finish(j, "", j.ctx.Err())
		return
	}
	e.mu.Lock()
	j.Status = "running"
	err := e.persist(j)
	e.mu.Unlock()
	if err != nil {
		e.finish(j, "", err)
		return
	}
	e.Events.emit("job.started", nil, "job_id", j.ID, "kind", j.Kind)
	var output string
	switch j.Kind {
	case "dream":
		e.background.Lock()
		defer e.background.Unlock()
		e.activity(j, "Dream · reflecting")
		output, err = e.dream(j, time.Now())
	case "reindex":
		e.background.Lock()
		defer e.background.Unlock()
		var n int
		n, err = e.Memory.Reindex(j.ctx, 100)
		output = fmt.Sprintf("Indexed %d memories.", n)
	default:
		output, err = e.turn(j)
	}
	e.finish(j, output, err)
}
func toolSpecs() []ToolSpec {
	specs := []ToolSpec{{Name: "shell", Description: "Run an installed command with sh -c. Declare network=true for network access, download=true for arbitrary file downloads, install=true for installation. Strict network policy asks consent for any network access; declared policy asks for downloads/installation. Subprocesses are owned by this invocation and cleaned up on completion.", Parameters: map[string]any{"type": "object", "properties": map[string]any{"command": map[string]any{"type": "string"}, "directory": map[string]any{"type": "string"}, "network": map[string]any{"type": "boolean"}, "download": map[string]any{"type": "boolean"}, "install": map[string]any{"type": "boolean"}}, "required": []string{"command"}}}, searchSpec(true)}
	specs = append(specs, fileToolSpecs()...)
	specs = append(specs, fetchToolSpec(), harnessSpec(), calendarSpec(), delegateSpec())
	specs = append(specs, sendFileSpec())
	return append(append(specs, stateToolSpecs()...), imageToolSpec())
}

func imageToolSpec() ToolSpec {
	return ToolSpec{Name: "view_image", Description: "Inspect a saved PNG, JPEG or WebP image inside your workspace. Use the path from an attachment, archive entry, or a locally created screenshot. The image is delivered as visual input; other file types are unsupported.", Parameters: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": []string{"path"}}}
}
func (e *Engine) tool(j *runningJob, c ToolCall) (string, error) {
	if j.RetryCount > 0 && !allowedRecoveryCall(c) {
		return "", errors.New("recovery only allows reads and replies to the original recipient")
	}
	if j.Kind == "delegate" {
		return e.delegateDispatch(j, c)
	}
	return e.toolShared(j, c)
}
func (e *Engine) toolShared(j *runningJob, c ToolCall) (string, error) {
	switch c.Name {
	case "delegate":
		return e.delegateTool(j, c.Arguments)
	case "calendar":
		return e.calendarTool(j, c.Arguments)
	case "harness":
		return e.harnessTool(j, c.Arguments)
	case "send_file":
		return e.queueFile(j, c.Arguments)
	case "web_fetch":
		if j.Kind == "initiative" && !e.Config.Autonomy.Search {
			return "", errors.New("web research for personal exploration is disabled")
		}
		return webFetch(j.operationContext(), newFetchClient(), c.Arguments)
	case "read", "write", "edit":
		return e.fileTool(j, c)
	case "view_image":
		if p, ok := e.Model.(*Provider); ok && !p.supportsImages() {
			return "", errors.New("visual input requires a vision-capable model using the Responses adapter")
		}
		a, err := e.inspectImage(j.ctx, c.Arguments)
		return jsonText(a), err
	case "memory", "schedule":
		return e.stateTool(j, c)
	case "shell":
		var a struct {
			Command, Directory string
			Network            bool
			Download           bool
			Install            bool
		}
		if err := json.Unmarshal([]byte(c.Arguments), &a); err != nil {
			return "", err
		}
		if strings.TrimSpace(a.Command) == "" || len(a.Command) > 32000 {
			return "", errors.New("invalid command")
		}
		if a.Directory == "" {
			a.Directory = "."
		}
		base := e.Config.WorkDir
		if j.Kind == "initiative" {
			base = e.Workspace()
		}
		if !filepath.IsAbs(a.Directory) {
			a.Directory = filepath.Join(base, a.Directory)
		}
		action := shellAction(a.Command, filepath.Clean(a.Directory), a.Network)
		if e.Config.NetworkPolicy == "declared" {
			action = declaredAction(a.Command, filepath.Clean(a.Directory), a.Network, a.Download, a.Install)
		} else if a.Download || a.Install {
			action.Network = true
			action.Reason = "Declared file download or package installation"
		}
		if j.Kind == "initiative" {
			root, rootErr := filepath.EvalSymlinks(e.Workspace())
			dir, dirErr := filepath.EvalSymlinks(action.Directory)
			if rootErr != nil || dirErr != nil || !within(root, dir) {
				return "", errors.New("personal exploration shell directory must be inside your workspace")
			}
			if a.Network || networkCommand.MatchString(a.Command) || action.Reason != "" {
				return "", errors.New("personal exploration uses local tools and optionally web_search; save download/install requests for the user")
			}
			action.Directory = dir
		}
		if err := e.allow(j, action); err != nil {
			return "", err
		}
		return runShell(j.ctx, action, e.Config.CommandTimeout)
	case "web_search":
		return e.searchTool(j, c.Arguments)
	default:
		return "", fmt.Errorf("unknown tool %q", c.Name)
	}
}
