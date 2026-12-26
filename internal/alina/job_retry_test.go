package alina

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func TestJobRetryRecoversBothUsersInTheirOriginalChats(t *testing.T) {
	root := familyEngine(t, modelFunc(func(_ context.Context, session string, messages []Message, tools []ToolSpec, _ func(string)) (Message, error) {
		if strings.HasPrefix(session, "original-") {
			name := strings.TrimPrefix(session, "original-")
			if hasTool(tools, "shell") || hasTool(tools, "harness") || hasTool(tools, "delegate") || !hasTool(tools, "web_fetch") || !strings.Contains(jsonText(messages), "Original request:") {
				return Message{}, errors.New("recovery lost its request or retained write tools")
			}
			return Message{Role: "assistant", Content: "Recovered " + name}, nil
		}
		if lastInteraction(messages).Role == "tool" {
			return Message{Role: "assistant", Content: "Queued both recoveries"}, nil
		}
		return Message{Role: "assistant", Calls: []ToolCall{
			{ID: "retry-self", Name: "harness", Arguments: `{"action":"retry","job_id":"failed-alex","reason":"Retry both reports"}`},
			{ID: "retry-relative", Name: "harness", Arguments: `{"action":"retry","job_id":"failed-bea","reason":"Retry both reports"}`},
			{ID: "retry-duplicate", Name: "harness", Arguments: `{"action":"retry","job_id":"failed-bea","reason":"Retry both reports"}`},
		}}, nil
	}))
	type sentMessage struct {
		Chat int64  `json:"chat_id"`
		Text string `json:"text"`
	}
	var sent []sentMessage
	client := &http.Client{Transport: fetchTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/sendMessage") {
			var message sentMessage
			if err := json.NewDecoder(r.Body).Decode(&message); err != nil {
				return nil, err
			}
			sent = append(sent, message)
		}
		return telegramFixtureResponse(200), nil
	})}
	tg := NewTelegram(root.AdminDir, root.Config.Telegram, root, client)
	home, _ := tg.engineFor(42)
	for _, person := range []struct {
		name string
		id   int64
	}{{"alex", 42}, {"bea", 84}, {"chris", 126}} {
		job := Job{ID: "failed-" + person.name, Session: "original-" + person.name, Input: "Find a local event", Kind: "chat", Status: "failed", Owner: telegramOwner(tg.Config, person.id), Created: time.Now().Add(-24 * time.Hour), Error: "network request failed"}
		// Include a legacy orphan from a different family in this archive.
		if err := home.persist(&runningJob{Job: job}); err != nil {
			t.Fatal(err)
		}
		if _, err := home.Memory.DB.Exec(`INSERT INTO memory_state VALUES(?, 'failed')`, "telegram-delivered:"+job.ID); err != nil {
			t.Fatal(err)
		}
	}
	var update tgUpdate
	if err := json.Unmarshal([]byte(`{"update_id":111,"message":{"message_id":20,"text":"Retry both reports","from":{"id":42},"chat":{"id":42,"type":"private"}}}`), &update); err != nil {
		t.Fatal(err)
	}
	if err := tg.process(root.ctx, update); err != nil {
		t.Fatal(err)
	}
	request := awaitStatus(t, home, tg.updateKey(update.ID), "completed")
	if _, err := home.requestJobRetry(&runningJob{Job: request, ctx: home.ctx}, "failed-chris", time.Now()); err == nil {
		t.Fatal("recovery accepted an owner from a different family")
	}
	for _, id := range []string{"failed-alex", "failed-bea"} {
		awaitStatus(t, home, id, jobRetryWait)
	}
	if _, err := home.runDueJobRetries(time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"failed-alex", "failed-bea"} {
		if job := awaitStatus(t, home, id, "completed"); job.RetryCount != 1 || job.RetryAtMS != 0 {
			t.Fatal("duplicate recovery", job)
		}
	}
	for range 2 {
		if _, err := tg.deliverPending(root.ctx); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]int64{"Recovered alex": 42, "Recovered bea": 84, "Queued both recoveries": 42}
	for _, got := range sent {
		if want[got.Text] != got.Chat {
			t.Fatalf("unexpected recipient or duplicate reply: %#v", got)
		}
		delete(want, got.Text)
	}
	if len(want) != 0 {
		t.Fatal("missing deliveries", want)
	}
}

func TestJobRetrySurvivesRestartAndWaitsForDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		c := DefaultConfig()
		c.WorkDir, c.Memory.Dream = dir, false
		first, err := NewEngine(dir, c, modelFunc(func(context.Context, string, []Message, []ToolSpec, func(string)) (Message, error) {
			return Message{}, &networkFailure{cause: syscall.ECONNRESET}
		}), nil)
		if err != nil {
			t.Fatal(err)
		}
		job, err := first.SubmitKey("task-original", "local", "Find an event for tomorrow", "cron-event")
		if err != nil {
			first.Close()
			t.Fatal(err)
		}
		waiting := awaitStatus(t, first, job.ID, jobRetryWait)
		first.Close()

		var calls atomic.Int32
		second, err := NewEngine(dir, c, modelFunc(func(_ context.Context, _ string, messages []Message, _ []ToolSpec, _ func(string)) (Message, error) {
			calls.Add(1)
			if !strings.Contains(jsonText(messages), "Find an event for tomorrow") {
				return Message{}, errors.New("original request missing after restart")
			}
			return Message{Role: "assistant", Content: "recovered report"}, nil
		}), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(second.Close)
		runIdleWorker(t, second.Scheduler.Run)
		time.Sleep(time.Until(time.UnixMilli(waiting.RetryAtMS)) - time.Millisecond)
		synctest.Wait()
		if calls.Load() != 0 {
			t.Fatal("retry fired before its deadline")
		}
		time.Sleep(time.Millisecond)
		got := awaitStatus(t, second, job.ID, "completed")
		if got.Owner != job.Owner || got.Session != job.Session || got.RetryCount != 1 || got.Output != "recovered report" || calls.Load() != 1 {
			t.Fatal("job did not recover in its original context", got)
		}
	})
}

func TestJobRetryDeduplicatesEachManualRequestAfterAnotherFailure(t *testing.T) {
	e := newTestEngine(t, modelFunc(func(context.Context, string, []Message, []ToolSpec, func(string)) (Message, error) {
		return Message{}, &remoteHTTPError{Status: 401}
	}))
	failed := Job{ID: "failed", Session: "original", Owner: "local", Kind: "chat", Input: "Recover a report", Status: "failed", Created: time.Now()}
	if err := e.persist(&runningJob{Job: failed}); err != nil {
		t.Fatal(err)
	}
	requests := []*runningJob{
		{Job: Job{ID: "request-a", Owner: "local", Kind: "chat"}, ctx: e.ctx},
		{Job: Job{ID: "request-b", Owner: "local", Kind: "chat"}, ctx: e.ctx},
	}
	for _, request := range requests {
		if job, err := e.requestJobRetry(request, failed.ID, time.Now()); err != nil || job.Status != jobRetryWait {
			t.Fatal("explicit request did not queue failed job", job, err)
		}
	}
	if _, err := e.runDueJobRetries(time.Now()); err != nil {
		t.Fatal(err)
	}
	awaitStatus(t, e, failed.ID, "failed")
	for _, request := range requests {
		if job, err := e.requestJobRetry(request, failed.ID, time.Now()); err != nil || job.Status != "failed" || job.RetryCount != 1 {
			t.Fatal("duplicate request queued another attempt", job, err)
		}
	}
}

func TestJobRetryBackoffStopsAndStopCancelsWaitingWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		e := newTestEngine(t, modelFunc(func(context.Context, string, []Message, []ToolSpec, func(string)) (Message, error) {
			calls.Add(1)
			return Message{}, &remoteHTTPError{Status: 503}
		}))
		e.Scheduler.tasks = map[string]ScheduledTask{}
		runIdleWorker(t, e.Scheduler.Run)
		a, err := e.SubmitKey("a", "local", "scheduled report A", "a")
		if err != nil {
			t.Fatal(err)
		}
		awaitStatus(t, e, a.ID, jobRetryWait)
		if count, err := e.stopOwnedJobs(e.ctx, "local", "stop-first"); err != nil || count != 1 {
			t.Fatal("stop did not capture waiting job", count, err)
		}
		awaitStatus(t, e, a.ID, "cancelled")

		b, err := e.SubmitKey("b", "local", "scheduled report B", "b")
		if err != nil {
			t.Fatal(err)
		}
		for _, delay := range jobRetryDelays {
			awaitStatus(t, e, b.ID, jobRetryWait)
			time.Sleep(delay)
			synctest.Wait()
		}
		if got := awaitStatus(t, e, b.ID, "failed"); got.RetryAtMS != 0 || got.RetryCount != len(jobRetryDelays) {
			t.Fatal("exhausted retry budget did not end the job", got)
		}
		time.Sleep(3 * time.Hour)
		synctest.Wait()
		if calls.Load() != int32(2+len(jobRetryDelays)) {
			t.Fatal("cancelled or exhausted retry ran again", calls.Load())
		}
	})
}

func TestJobRetryNetworkRecoveryBringsAttemptForward(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		e := newTestEngine(t, modelFunc(func(context.Context, string, []Message, []ToolSpec, func(string)) (Message, error) {
			if calls.Add(1) == 1 {
				return Message{}, &networkFailure{cause: syscall.ECONNRESET}
			}
			return Message{Role: "assistant", Content: "recovered"}, nil
		}))
		e.Scheduler.tasks = map[string]ScheduledTask{}
		runIdleWorker(t, e.Scheduler.Run)
		job, err := e.SubmitKey("report", "local", "write the report", "report")
		if err != nil {
			t.Fatal(err)
		}
		waiting := awaitStatus(t, e, job.ID, jobRetryWait)
		other, err := e.SubmitKey("other", "local", "ping", "other")
		if err != nil {
			t.Fatal(err)
		}
		awaitStatus(t, e, other.ID, "completed")
		synctest.Wait()
		got := awaitStatus(t, e, job.ID, "completed")
		if calls.Load() != 3 || got.RetryCount != 1 || time.Now().UnixMilli() >= waiting.RetryAtMS {
			t.Fatal("recovery waited for the original retry deadline", got)
		}
	})
}

func TestJobRetryClassifiesFailuresAndLimitsTools(t *testing.T) {
	for _, err := range []error{&networkFailure{cause: &net.DNSError{IsTemporary: true}}, &networkFailure{cause: syscall.ECONNRESET}, context.DeadlineExceeded, &remoteHTTPError{Status: 503}, &providerResponseError{Event: "stream.interrupted"}} {
		if !retryableJobError(err) {
			t.Errorf("should recover %v", err)
		}
	}
	for _, err := range []error{context.Canceled, &networkFailure{cause: &net.DNSError{IsNotFound: true}}, &networkFailure{cause: &tls.CertificateVerificationError{}}, &remoteHTTPError{Status: 401}, &remoteHTTPError{Status: 429}, &providerResponseError{Event: "response.failed", Code: "insufficient_quota"}} {
		if retryableJobError(err) {
			t.Errorf("should stop after %v", err)
		}
	}
	for _, call := range []ToolCall{
		{Name: "write"}, {Name: "shell"}, {Name: "delegate"}, {Name: "schedule"},
		{Name: "calendar", Arguments: `{"action":"create"}`}, {Name: "memory", Arguments: `{"action":"note"}`},
	} {
		if allowedRecoveryCall(call) {
			t.Errorf("recovery allowed %s %s", call.Name, call.Arguments)
		}
	}
	if !allowedRecoveryCall(ToolCall{Name: "calendar", Arguments: `{"action":"events"}`}) || !allowedRecoveryCall(ToolCall{Name: "web_fetch"}) {
		t.Fatal("recovery rejected read-only research")
	}
}
