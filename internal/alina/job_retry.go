package alina

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"slices"
	"strings"
	"time"
)

const jobRetryWait = "retry_wait"

var jobRetryDelays = [...]time.Duration{
	15 * time.Second, time.Minute, 5 * time.Minute, 15 * time.Minute,
	time.Hour, 2 * time.Hour, 4 * time.Hour, 8 * time.Hour,
}

func retryableJobError(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	var remote *remoteHTTPError
	if errors.As(err, &remote) {
		switch remote.Status {
		case 408, 500, 502, 503, 504:
			return true
		}
		return false
	}
	var provider *providerResponseError
	if errors.As(err, &provider) {
		return provider.Event == "stream.interrupted" || provider.retryable()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var network *networkFailure
	if !errors.As(err, &network) {
		return false
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return !dns.IsNotFound
	}
	var certificate *tls.CertificateVerificationError
	return !errors.As(err, &certificate)
}

func (e *Engine) canRetryJob(job Job) bool {
	if job.Kind != "" && job.Kind != "chat" && job.Kind != "scheduled" || job.Continuation != "" || job.ServiceNotice != "" {
		return false
	}
	if strings.HasPrefix(job.Owner, "telegram:") && !e.Config.Telegram.Enabled {
		return false
	}
	if len(e.Config.Users) == 0 {
		return job.Owner == "local" || e.Config.Telegram.OwnerID > 0 && job.Owner == telegramOwner(e.Config.Telegram, e.Config.Telegram.OwnerID)
	}
	person, ok := e.Config.person(job.Owner)
	return ok && person.scope() == e.Scope
}

// The current conversation authorizes recovery. Only the saved job chooses its recipient.
func (e *Engine) requestJobRetry(request *runningJob, id string, now time.Time) (Job, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !safeID(request.ID) || !e.canRetryJob(request.Job) || request.RetryCount > 0 || request.Kind == "scheduled" || strings.HasPrefix(request.ID, "cron-") {
		return Job{}, errors.New("request recovery from a direct user conversation")
	}
	if request.ctx.Err() != nil {
		return Job{}, request.ctx.Err()
	}
	job, ok := e.getLocked(id)
	if !ok || !e.canRetryJob(job) || len(e.Config.Users) == 0 && job.Owner != request.Owner {
		return Job{}, errors.New("job not found in your family or personal scope")
	}
	queue := job.Status == "failed" || job.Status == jobRetryWait
	if !queue && job.RetryCount == 0 {
		return Job{}, errors.New("only a failed job can be retried")
	}
	// Record the user's request and the queue update together. Another relative
	// may ask while the attempt is pending or running.
	tx, err := e.Memory.DB.BeginTx(request.ctx, nil)
	if err != nil {
		return Job{}, err
	}
	defer tx.Rollback()
	key := "job-retry:" + contentID(job.ID+"\n"+request.ID)
	result, err := tx.Exec(`INSERT OR IGNORE INTO memory_state VALUES(?, 'requested')`, key)
	if err != nil {
		return Job{}, err
	}
	added, err := result.RowsAffected()
	if err != nil {
		return Job{}, err
	}
	if added == 0 {
		return job, nil
	}
	if queue {
		job.Status, job.Activity = jobRetryWait, "Waiting for retry"
		job.RetryAtMS = now.UnixMilli()
		if _, err = tx.Exec(saveJobSQL, job.ID, job.Owner, job.Created.Format(time.RFC3339Nano), job.Status, jsonText(job)); err != nil {
			return Job{}, err
		}
	}
	if err = tx.Commit(); err != nil {
		return Job{}, err
	}
	if queue {
		e.jobChanged.wake()
	}
	return job, nil
}

// The scheduler owns retry timers. Waiting jobs stay durable without tying up a
// session, a model slot, or the active job queue.
func (e *Engine) runDueJobRetries(now time.Time) (time.Time, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for {
		var id string
		var retryAtMS int64
		err := e.Memory.DB.QueryRow(`SELECT id,json_extract(payload,'$.retry_at_ms') FROM jobs
WHERE status='retry_wait' ORDER BY json_extract(payload,'$.retry_at_ms') LIMIT 1`).Scan(&id, &retryAtMS)
		if errors.Is(err, sql.ErrNoRows) {
			return time.Time{}, nil
		}
		if err != nil {
			return time.Time{}, err
		}
		at := time.UnixMilli(retryAtMS)
		if at.After(now) {
			return at, nil
		}
		job, ok := e.getLocked(id)
		if !ok {
			return time.Time{}, errors.New("missing waiting job")
		}
		if !e.canRetryJob(job) || now.Sub(at) > 2*time.Hour {
			job.Status, job.Activity, job.RetryAtMS = "failed", "", 0
			if err := e.persist(&runningJob{Job: job}); err != nil {
				return time.Time{}, err
			}
			e.Events.emit("job.retry_skipped", nil, "job_id", job.ID)
			continue
		}
		if e.ctx.Err() != nil || e.global.restarting.Load() || e.inFlight >= 16 {
			return now.Add(5 * time.Second), nil
		}
		job.RetryCount++
		job.RetryAtMS = 0
		job.Error, job.Output, job.Activity = "", "", ""
		job.Partial = false
		if _, err := e.startJobLocked(job, ""); err != nil {
			return time.Time{}, err
		}
		e.Events.emit("job.retry_started", nil, "job_id", job.ID, "attempt", job.RetryCount)
	}
}

func (e *Engine) expediteJobRetries(ctx context.Context, now time.Time) {
	for _, scope := range e.engines() {
		scope.mu.Lock()
		result, err := scope.Memory.DB.ExecContext(ctx, `UPDATE jobs SET payload=json_set(payload,'$.retry_at_ms',?)
WHERE status='retry_wait' AND json_extract(payload,'$.retry_at_ms')>?`, now.UnixMilli(), now.UnixMilli())
		scope.mu.Unlock()
		if err != nil {
			e.Events.emit("job.retry_wake_failed", err)
			continue
		}
		if count, err := result.RowsAffected(); err == nil && count > 0 {
			e.jobChanged.wake()
		}
	}
}

func cancelWaitingRetry(job Job) Job {
	job.Status, job.Activity, job.RetryAtMS = "cancelled", "", 0
	job.Output, job.Error = "", context.Canceled.Error()
	return job
}

// A recovery can finish research and reply to the original user. Remote writes,
// shell commands, delegation, and new schedules are outside that authority.
var recoveryTools = map[string][]string{
	"read": nil, "view_image": nil, "web_search": nil, "web_fetch": nil, "send_file": nil,
	"calendar": {"list", "events", "get"}, "memory": {"search", "read"},
}

func allowedRecoveryCall(call ToolCall) bool {
	actions, ok := recoveryTools[call.Name]
	if len(actions) == 0 {
		return ok
	}
	var args struct{ Action string }
	return json.Unmarshal([]byte(call.Arguments), &args) == nil && slices.Contains(actions, args.Action)
}
