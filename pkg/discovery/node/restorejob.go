package node

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// A restore job applies a preview of any size in the background. It runs on the
// node, so a caller that disconnects neither stops it nor loses its result.
//
// It is the same sequence of guarded local writes as ApplyRestore, one key at a
// time. Cancelling takes effect between keys, and what was already written
// stays written: undoing it would be another restore, over whatever other nodes
// have written since.

// RestoreState is where a job stands.
type RestoreState string

const (
	RestoreRunning   RestoreState = "running"
	RestoreDone      RestoreState = "done"
	RestoreCancelled RestoreState = "cancelled"
)

// RestorePhase is what a running job is doing.
type RestorePhase string

const (
	// RestorePreparing asks peers for their clocks, so the restored versions
	// outrank what they hold.
	RestorePreparing RestorePhase = "preparing"
	RestoreWriting   RestorePhase = "writing"
	// RestoreComparing checks whether the replicas agree. Every write is done
	// by then, so there is nothing left to cancel.
	RestoreComparing RestorePhase = "comparing"
)

const (
	// RestorePending is a key a running job has not reached yet.
	RestorePending RepairStatus = "pending"
	// RestoreNotAttempted is a key a cancelled job never reached.
	RestoreNotAttempted RepairStatus = "not-attempted"
)

const (
	keptRestoreJobs = 4
	maxJobPage      = 500
	// Each write is a datagram to every peer. Unpaced, a large restore overruns
	// their socket buffers and leaves most of the work to anti-entropy.
	restoreBurst = 50
	restorePause = 10 * time.Millisecond
)

var (
	// ErrRestoreBusy means another job is still running on this node.
	ErrRestoreBusy = errors.New("another restore is running on this node; wait for it or cancel it")
	// ErrNoRestoreJob means the job is unknown, or old enough to be forgotten.
	ErrNoRestoreJob = errors.New("no such restore job; a node keeps its last few, until it restarts")
)

// RestoreJob is a job's state with one page of its results. Results name keys,
// statuses and versions, never values.
type RestoreJob struct {
	ID            string       `json:"id"`
	PlanID        string       `json:"plan_id"`
	Cluster       string       `json:"cluster"`
	NodeID        string       `json:"node_id"`
	SourceCluster string       `json:"source_cluster,omitempty"`
	SourceNode    string       `json:"source_node,omitempty"`
	State         RestoreState `json:"state"`
	Phase         RestorePhase `json:"phase,omitempty"`
	StartedAt     int64        `json:"started_at"`
	FinishedAt    int64        `json:"finished_at,omitempty"`

	Total        int `json:"total"`
	Processed    int `json:"processed"`
	Restored     int `json:"restored"`
	Changed      int `json:"changed"`
	Refused      int `json:"refused"`
	NotAttempted int `json:"not_attempted"`

	// Applied means every selected key was written on this node. Converged is
	// the separate question of whether every peer was reached and agrees.
	Applied   bool               `json:"applied"`
	Converged bool               `json:"converged"`
	After     *ConsistencyReport `json:"after,omitempty"`

	Offset  int             `json:"offset"`
	Next    int             `json:"next"`
	Matched int             `json:"matched"`
	Items   []RepairOutcome `json:"items"`
}

type restoreJob struct {
	// state and outcomes are guarded by Node.restoreMu.
	state    RestoreJob
	outcomes []RepairOutcome
	stopping bool
	cancel   chan struct{}
}

// StartRestore applies the named keys of a preview, or all of them, in the
// background. One job runs at a time.
func (n *Node) StartRestore(planID string, keys []string, all bool) (RestoreJob, error) {
	if all == (len(keys) > 0) {
		return RestoreJob{}, fmt.Errorf("select keys, or all of them, but not both")
	}
	if err := n.Members.CheckWrite(); err != nil {
		return RestoreJob{}, err
	}
	plan, err := n.restorePlan(planID)
	if err != nil {
		return RestoreJob{}, err
	}
	if !all {
		if plan.Items, err = selectItems(plan.Items, keys); err != nil {
			return RestoreJob{}, err
		}
	}
	if len(plan.Items) == 0 {
		return RestoreJob{}, fmt.Errorf("the preview has no differences to restore")
	}
	job := &restoreJob{cancel: make(chan struct{}), outcomes: make([]RepairOutcome, len(plan.Items))}
	for i, item := range plan.Items {
		job.outcomes[i] = RepairOutcome{Key: item.Key, Status: RestorePending}
	}
	job.state = RestoreJob{
		ID: uuid.NewString(), PlanID: plan.ID, Cluster: n.cfg.Cluster, NodeID: n.Model.NodeID,
		SourceCluster: plan.SourceCluster, SourceNode: plan.SourceNode,
		State: RestoreRunning, Phase: RestorePreparing,
		StartedAt: time.Now().Unix(), Total: len(plan.Items), Next: -1,
	}

	n.restoreMu.Lock()
	defer n.restoreMu.Unlock()
	select {
	case <-n.stop:
		return RestoreJob{}, fmt.Errorf("the node is stopping")
	default:
	}
	for _, other := range n.restoreJobs {
		if other.state.State == RestoreRunning {
			return RestoreJob{}, ErrRestoreBusy
		}
	}
	n.restoreJobs = append(n.restoreJobs, job)
	if extra := len(n.restoreJobs) - keptRestoreJobs; extra > 0 {
		n.restoreJobs = append([]*restoreJob(nil), n.restoreJobs[extra:]...)
	}
	// Stop closes n.stop under this lock, so it always waits for this one.
	n.wg.Add(1)
	go n.runRestore(job, plan)
	return job.page(0, 0, ""), nil
}

func (n *Node) runRestore(job *restoreJob, plan RepairPlan) {
	defer n.wg.Done()
	floor := n.repairFloor()
	n.setRestorePhase(job, RestoreWriting)
	for i, item := range plan.Items {
		if job.stopped(n.stop) {
			break
		}
		if i > 0 && i%restoreBurst == 0 && !job.pause(n.stop) {
			break
		}
		outcome := n.applyRepairItem(plan, item, floor)
		n.restoreMu.Lock()
		job.outcomes[i] = outcome
		job.state.Processed++
		switch outcome.Status {
		case RepairRewritten:
			job.state.Restored++
		case RepairChanged:
			job.state.Changed++
		default:
			job.state.Refused++
		}
		n.restoreMu.Unlock()
	}

	n.restoreMu.Lock()
	unfinished := job.state.Processed < job.state.Total
	if !unfinished {
		job.state.Phase = RestoreComparing
	}
	n.restoreMu.Unlock()
	var after *ConsistencyReport
	if !unfinished {
		report := n.CheckConsistency()
		after = &report
	}

	n.restoreMu.Lock()
	s := &job.state
	s.State, s.Phase, s.FinishedAt = RestoreDone, "", time.Now().Unix()
	if unfinished {
		s.State = RestoreCancelled
		s.NotAttempted = s.Total - s.Processed
		for i := s.Processed; i < s.Total; i++ {
			job.outcomes[i].Status = RestoreNotAttempted
		}
	}
	s.Applied = s.Restored == s.Total
	s.After = after
	s.Converged = after != nil && after.Converged && after.Unreachable == 0
	done := *s
	n.restoreMu.Unlock()

	verb := "restored"
	if unfinished {
		verb = "restore cancelled after writing"
	}
	n.logActivity("%s %d of %d key(s) from a backup (%d changed since the preview, %d refused)",
		verb, done.Restored, done.Total, done.Changed, done.Refused)
}

func (n *Node) setRestorePhase(job *restoreJob, phase RestorePhase) {
	n.restoreMu.Lock()
	job.state.Phase = phase
	n.restoreMu.Unlock()
}

func (j *restoreJob) stopped(stop <-chan struct{}) bool {
	select {
	case <-j.cancel:
		return true
	case <-stop:
		return true
	default:
		return false
	}
}

// pause waits between bursts, and reports whether to carry on.
func (j *restoreJob) pause(stop <-chan struct{}) bool {
	timer := time.NewTimer(restorePause)
	defer timer.Stop()
	select {
	case <-j.cancel:
		return false
	case <-stop:
		return false
	case <-timer.C:
		return true
	}
}

// page copies the job with the results from offset on, at most limit of them
// and only those with the given status when there is one. The caller holds
// restoreMu.
func (j *restoreJob) page(offset, limit int, status RepairStatus) RestoreJob {
	out := j.state
	out.Items = []RepairOutcome{}
	out.Next = -1
	if offset < 0 {
		offset = 0
	}
	out.Offset = offset
	for _, o := range j.outcomes {
		if status != "" && o.Status != status {
			continue
		}
		if out.Matched >= offset && len(out.Items) < limit {
			out.Items = append(out.Items, o)
		}
		out.Matched++
	}
	if end := offset + len(out.Items); limit > 0 && end < out.Matched {
		out.Next = end
	}
	return out
}

// RestoreJobs lists the jobs this node remembers, newest first, without results.
func (n *Node) RestoreJobs() []RestoreJob {
	n.restoreMu.Lock()
	defer n.restoreMu.Unlock()
	out := make([]RestoreJob, 0, len(n.restoreJobs))
	for i := len(n.restoreJobs) - 1; i >= 0; i-- {
		job := n.restoreJobs[i].page(0, 0, "")
		job.After = nil
		out = append(out, job)
	}
	return out
}

// RestoreJobPage returns a job with a page of its per-key results.
func (n *Node) RestoreJobPage(id string, offset, limit int, status RepairStatus) (RestoreJob, error) {
	if limit <= 0 {
		limit = 100
	} else if limit > maxJobPage {
		limit = maxJobPage
	}
	n.restoreMu.Lock()
	defer n.restoreMu.Unlock()
	job := n.findRestore(id)
	if job == nil {
		return RestoreJob{}, ErrNoRestoreJob
	}
	return job.page(offset, limit, status), nil
}

// CancelRestore asks a job to stop before its next key. Cancelling one that has
// finished changes nothing and returns how it ended.
func (n *Node) CancelRestore(id string) (RestoreJob, error) {
	n.restoreMu.Lock()
	defer n.restoreMu.Unlock()
	job := n.findRestore(id)
	if job == nil {
		return RestoreJob{}, ErrNoRestoreJob
	}
	if !job.stopping {
		job.stopping = true
		close(job.cancel)
	}
	return job.page(0, 0, ""), nil
}

func (n *Node) findRestore(id string) *restoreJob {
	for _, job := range n.restoreJobs {
		if job.state.ID == id {
			return job
		}
	}
	return nil
}
