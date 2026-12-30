package build

import (
	"context"
	"fmt"
	"time"

	"github.com/MobAI-App/ios-builder/internal/github"
)

// maxMacRetries bounds how often a run is asked for again after GitHub had no
// free Mac. GitHub gives up after about 15 minutes, so this is about 5 hours.
const maxMacRetries = 20

// refusedWithin tells a job GitHub refused from one no machine took: a refusal,
// such as a branch that may not use an Environment, comes within seconds.
const refusedWithin = time.Minute

// macRetryDelay is a variable so tests do not wait.
var macRetryDelay = 30 * time.Second

// runAPI is the part of the GitHub client that waiting for a run needs.
type runAPI interface {
	PollForWorkflowCompletion(ctx context.Context, owner, repo string, runID int64, timeout time.Duration, onPoll func()) (*github.WorkflowRun, error)
	GetWorkflowRun(ctx context.Context, owner, repo string, runID int64) (*github.WorkflowRun, error)
	ListRunJobs(ctx context.Context, owner, repo string, runID int64) ([]github.Job, error)
	RerunFailedJobs(ctx context.Context, owner, repo string, runID int64) error
}

// waitForRun waits for a run to complete. A run that failed only because no
// machine took a job is continued from that job; timeout applies to each
// attempt. A job that did run is never repeated.
func (c *Coordinator) waitForRun(ctx context.Context, api runAPI, owner, repo string, runID int64, timeout time.Duration, phase Phase, onPoll func()) (*github.WorkflowRun, error) {
	for retry := 1; ; retry++ {
		run, err := api.PollForWorkflowCompletion(ctx, owner, repo, runID, timeout, onPoll)
		if err != nil || run.Conclusion != "failure" || retry > maxMacRetries {
			return run, err
		}
		jobs, err := api.ListRunJobs(ctx, owner, repo, runID)
		if err != nil || !stoppedWithoutMac(jobs) {
			return run, nil
		}
		c.progress.Update(phase, fmt.Sprintf("GitHub had no free machine. Asking again (%d of %d)...", retry, maxMacRetries))
		if err := pause(ctx, macRetryDelay); err != nil {
			return nil, err
		}
		if err := api.RerunFailedJobs(ctx, owner, repo, runID); err != nil {
			c.progress.Warn(err.Error())
			return run, nil
		}
		// The finished attempt stays visible for a moment after the request.
		for checks := 0; checks < 20; checks++ {
			current, err := api.GetWorkflowRun(ctx, owner, repo, runID)
			if err == nil && (current.RunAttempt > run.RunAttempt || current.Status != "completed") {
				break
			}
			if err := pause(ctx, macRetryDelay/10); err != nil {
				return nil, err
			}
		}
	}
}

// stoppedWithoutMac reports whether every failed job failed because no machine
// took it.
func stoppedWithoutMac(jobs []github.Job) bool {
	starved := false
	for i := range jobs {
		job := &jobs[i]
		switch job.Conclusion {
		case "success", "skipped":
		// GitHub closes a job no machine took with either of these. A run the
		// user cancels ends as cancelled itself and never gets here.
		case "failure", "cancelled":
			if job.RunnerName != "" || len(job.Steps) > 0 || job.CompletedAt.Sub(job.StartedAt) < refusedWithin {
				return false
			}
			starved = true
		default:
			return false
		}
	}
	return starved
}

func pause(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
