package build

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/MobAI-App/ios-builder/internal/github"
)

type fakeRuns struct {
	attempts [][]github.Job
	current  int
}

func (f *fakeRuns) run() *github.WorkflowRun {
	conclusion := "success"
	for i := range f.attempts[f.current] {
		// GitHub calls a run with a job it closed itself failed.
		if c := f.attempts[f.current][i].Conclusion; c == "failure" || c == "cancelled" {
			conclusion = "failure"
		}
	}
	return &github.WorkflowRun{RunAttempt: f.current + 1, Status: "completed", Conclusion: conclusion}
}

func (f *fakeRuns) PollForWorkflowCompletion(context.Context, string, string, int64, time.Duration, func()) (*github.WorkflowRun, error) {
	return f.run(), nil
}
func (f *fakeRuns) GetWorkflowRun(context.Context, string, string, int64) (*github.WorkflowRun, error) {
	return f.run(), nil
}
func (f *fakeRuns) ListRunJobs(context.Context, string, string, int64) ([]github.Job, error) {
	return f.attempts[f.current], nil
}
func (f *fakeRuns) RerunFailedJobs(context.Context, string, string, int64) error {
	f.current++
	return nil
}

func TestWaitForRunAsksAgainOnlyWhenNoMachineTookTheJob(t *testing.T) {
	macRetryDelay = time.Millisecond
	start := time.Now()
	starved := github.Job{Conclusion: "failure", StartedAt: start, CompletedAt: start.Add(15 * time.Minute)}
	cancelled := github.Job{Conclusion: "cancelled", StartedAt: start, CompletedAt: start.Add(15 * time.Minute)}
	refused := github.Job{Conclusion: "failure", StartedAt: start, CompletedAt: start.Add(2 * time.Second)}
	ran := github.Job{Conclusion: "failure", RunnerName: "mac", StartedAt: start, CompletedAt: start.Add(15 * time.Minute)}
	passed := github.Job{Conclusion: "success", RunnerName: "mac"}
	skipped := github.Job{Conclusion: "skipped"}
	for name, test := range map[string]struct {
		attempts   [][]github.Job
		attempt    int
		conclusion string
	}{
		"free Mac on the third attempt": {[][]github.Job{{starved, skipped}, {starved, skipped}, {passed, passed}}, 3, "success"},
		"starved signing job":           {[][]github.Job{{passed, starved}, {passed, passed}}, 2, "success"},
		"closed by GitHub as cancelled": {[][]github.Job{{cancelled, skipped}, {passed}}, 2, "success"},
		"real build failure":            {[][]github.Job{{ran, skipped}, {passed}}, 1, "failure"},
		"refused by GitHub":             {[][]github.Job{{refused}, {passed}}, 1, "failure"},
	} {
		t.Run(name, func(t *testing.T) {
			c := &Coordinator{progress: NewProgress(io.Discard)}
			run, err := c.waitForRun(context.Background(), &fakeRuns{attempts: test.attempts}, "o", "r", 1, time.Minute, PhaseBuilding, nil)
			if err != nil || run.RunAttempt != test.attempt || run.Conclusion != test.conclusion {
				t.Fatalf("run = %+v, %v; want attempt %d %s", run, err, test.attempt, test.conclusion)
			}
		})
	}
}
