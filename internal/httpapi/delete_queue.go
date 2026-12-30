package httpapi

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/chnzzh/hostpin/internal/model"
	"github.com/chnzzh/hostpin/internal/store"
)

const (
	defaultDeleteSyncWait = 3 * time.Second
	deleteJobTimeout      = 30 * time.Minute
)

func (a *API) isDeletingNode(id string) bool {
	if id == "" {
		return false
	}
	a.deleteMu.Lock()
	_, deleting := a.deletingNodes[id]
	a.deleteMu.Unlock()
	return deleting
}

func (a *API) isDeletingTask(id int64) bool {
	if id <= 0 {
		return false
	}
	a.deleteMu.Lock()
	_, deleting := a.deletingTasks[id]
	a.deleteMu.Unlock()
	return deleting
}

func (a *API) excludeDeletingNodes(nodes []model.Node) []model.Node {
	a.deleteMu.Lock()
	if len(a.deletingNodes) == 0 {
		a.deleteMu.Unlock()
		return nodes
	}
	deleting := make(map[string]struct{}, len(a.deletingNodes))
	for id := range a.deletingNodes {
		deleting[id] = struct{}{}
	}
	a.deleteMu.Unlock()

	filtered := make([]model.Node, 0, len(nodes))
	for _, node := range nodes {
		if _, skip := deleting[node.ID]; !skip {
			filtered = append(filtered, node)
		}
	}
	return filtered
}

func (a *API) excludeDeletingTasks(tasks []model.ProbeTask) []model.ProbeTask {
	a.deleteMu.Lock()
	if len(a.deletingTasks) == 0 && len(a.deletingNodes) == 0 {
		a.deleteMu.Unlock()
		return tasks
	}
	deletingTasks := make(map[int64]struct{}, len(a.deletingTasks))
	for id := range a.deletingTasks {
		deletingTasks[id] = struct{}{}
	}
	deletingNodes := make(map[string]struct{}, len(a.deletingNodes))
	for id := range a.deletingNodes {
		deletingNodes[id] = struct{}{}
	}
	a.deleteMu.Unlock()

	filtered := make([]model.ProbeTask, 0, len(tasks))
	for _, task := range tasks {
		if _, skip := deletingTasks[task.ID]; skip {
			continue
		}
		if task.TargetNodeID != "" {
			if _, skip := deletingNodes[task.TargetNodeID]; skip {
				continue
			}
		}
		filtered = append(filtered, task)
	}
	return filtered
}

func (a *API) getActiveNode(ctx context.Context, id string) (model.Node, error) {
	if a.isDeletingNode(id) {
		return model.Node{}, store.ErrNotFound
	}
	return a.store.GetNode(ctx, id)
}

func (a *API) listActiveNodes(ctx context.Context, includeHidden bool) ([]model.Node, error) {
	nodes, err := a.store.ListNodes(ctx, includeHidden)
	if err != nil {
		return nil, err
	}
	return a.excludeDeletingNodes(nodes), nil
}

func (a *API) listActiveLatencyNodes(ctx context.Context, includeHidden bool) ([]model.Node, error) {
	nodes, err := a.store.ListLatencyNodes(ctx, includeHidden)
	if err != nil {
		return nil, err
	}
	return a.excludeDeletingNodes(nodes), nil
}

func (a *API) listActiveProbeTasks(ctx context.Context, nodeID string) ([]model.ProbeTask, error) {
	if nodeID != "" && a.isDeletingNode(nodeID) {
		return nil, store.ErrNotFound
	}
	tasks, err := a.store.ListProbeTasks(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	return a.excludeDeletingTasks(tasks), nil
}

func (a *API) listAllActiveProbeTasks(ctx context.Context) ([]model.ProbeTask, error) {
	tasks, err := a.store.ListAllProbeTasks(ctx)
	if err != nil {
		return nil, err
	}
	return a.excludeDeletingTasks(tasks), nil
}

func (a *API) waitPendingDeletes(ctx context.Context) error {
	for {
		a.deleteMu.Lock()
		var waitCh chan struct{}
		for _, ch := range a.deletingNodes {
			waitCh = ch
			break
		}
		if waitCh == nil {
			for _, ch := range a.deletingTasks {
				waitCh = ch
				break
			}
		}
		a.deleteMu.Unlock()
		if waitCh == nil {
			return nil
		}
		select {
		case <-waitCh:
		case <-ctx.Done():
			return ctx.Err()
		case <-a.shutdown:
			return context.Canceled
		}
	}
}

func (a *API) deleteSyncDuration() time.Duration {
	if a.deleteSyncWait > 0 {
		return a.deleteSyncWait
	}
	return defaultDeleteSyncWait
}

func (a *API) runDeleteWorker() {
	defer a.deleteWG.Done()
	rootCtx, rootCancel := a.connectionContext(context.Background())
	defer rootCancel()

	for {
		a.deleteMu.Lock()
		if len(a.deleteJobs) == 0 {
			a.deleteWorkerRunning = false
			a.deleteMu.Unlock()
			return
		}
		job := a.deleteJobs[0]
		a.deleteJobs[0] = nil
		a.deleteJobs = a.deleteJobs[1:]
		a.deleteMu.Unlock()

		jobCtx, jobCancel := context.WithTimeout(rootCtx, deleteJobTimeout)
		job(jobCtx)
		jobCancel()
	}
}

func (a *API) deleteNodeDetached(id, actor, auditAction, auditDetail string) error {
	a.invalidateLatencyCache()
	a.revokeAgentStreams(id)
	a.hub.Delete(id)
	a.traffic.Delete(id)

	wait := a.deleteSyncDuration()

	a.deleteMu.Lock()
	if a.deleteStopping {
		a.deleteMu.Unlock()
		return errors.New("server is shutting down")
	}
	if existing, ok := a.deletingNodes[id]; ok {
		a.deleteMu.Unlock()
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-existing:
		case <-timer.C:
		}
		return nil
	}
	if a.deletingNodes == nil {
		a.deletingNodes = make(map[string]chan struct{})
	}
	done := make(chan struct{})
	errCh := make(chan error, 1)
	a.deletingNodes[id] = done
	a.deleteJobs = append(a.deleteJobs, func(jobCtx context.Context) {
		err := a.store.DeleteNode(jobCtx, id)
		a.invalidateLatencyCache()
		a.revokeAgentStreams(id)
		a.hub.Delete(id)
		a.traffic.Delete(id)
		if err == nil && auditAction != "" {
			_ = a.store.AppendAudit(jobCtx, actor, auditAction, id, auditDetail, time.Now().UTC())
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			a.logger.Error("delete node", "node", id, "error", err)
		}
		a.deleteMu.Lock()
		delete(a.deletingNodes, id)
		a.deleteMu.Unlock()
		errCh <- err
		close(done)
	})
	if !a.deleteWorkerRunning {
		a.deleteWorkerRunning = true
		a.deleteWG.Add(1)
		go a.runDeleteWorker()
	}
	a.deleteMu.Unlock()

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-done:
		return <-errCh
	case <-timer.C:
		return nil
	}
}

func (a *API) deleteProbeTaskDetached(id int64, actor, auditAction, auditDetail string) error {
	a.invalidateLatencyCache()

	wait := a.deleteSyncDuration()

	a.deleteMu.Lock()
	if a.deleteStopping {
		a.deleteMu.Unlock()
		return errors.New("server is shutting down")
	}
	if existing, ok := a.deletingTasks[id]; ok {
		a.deleteMu.Unlock()
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-existing:
		case <-timer.C:
		}
		return nil
	}
	if a.deletingTasks == nil {
		a.deletingTasks = make(map[int64]chan struct{})
	}
	done := make(chan struct{})
	errCh := make(chan error, 1)
	a.deletingTasks[id] = done
	a.deleteJobs = append(a.deleteJobs, func(jobCtx context.Context) {
		err := a.store.DeleteProbeTask(jobCtx, id)
		a.invalidateLatencyCache()
		if err == nil && auditAction != "" {
			_ = a.store.AppendAudit(jobCtx, actor, auditAction, strconv.FormatInt(id, 10), auditDetail, time.Now().UTC())
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			a.logger.Error("delete probe task", "task_id", id, "error", err)
		}
		a.deleteMu.Lock()
		delete(a.deletingTasks, id)
		a.deleteMu.Unlock()
		errCh <- err
		close(done)
	})
	if !a.deleteWorkerRunning {
		a.deleteWorkerRunning = true
		a.deleteWG.Add(1)
		go a.runDeleteWorker()
	}
	a.deleteMu.Unlock()

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-done:
		return <-errCh
	case <-timer.C:
		return nil
	}
}
