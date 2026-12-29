package agent

import (
	"context"

	"github.com/yurika0211/luckyagent-tools/autonomy"
)

func (a *Agent) startAutonomyResultReporter() {
	if a == nil || a.autonomy == nil || a.autonomy.Pool() == nil {
		return
	}

	a.autonomyResultsMu.Lock()
	if a.autonomyResultsCancel != nil {
		a.autonomyResultsMu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.autonomyResultsCancel = cancel
	results := a.autonomy.Pool().Results()
	a.autonomyResultsMu.Unlock()

	go a.consumeAutonomyResults(ctx, results)
}

func (a *Agent) stopAutonomyResultReporter() {
	if a == nil {
		return
	}
	a.autonomyResultsMu.Lock()
	cancel := a.autonomyResultsCancel
	a.autonomyResultsCancel = nil
	a.autonomyResultsMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (a *Agent) consumeAutonomyResults(ctx context.Context, results <-chan *autonomy.WorkerResult) {
	for {
		select {
		case <-ctx.Done():
			return
		case result, ok := <-results:
			if !ok {
				return
			}
			if result == nil {
				continue
			}
			a.observeAutonomyWorkerResult(result)
		}
	}
}

// Results is an in-process observation stream, not an outbox. The host
// projects owned deliveries from the committed queue, including after restart.
func (a *Agent) observeAutonomyWorkerResult(result *autonomy.WorkerResult) {
	if result != nil && result.State != autonomy.TaskReady {
		a.recordAutonomyResult(string(result.State))
	}
}
