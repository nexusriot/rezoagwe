package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/transport"
)

func previewOf(t *testing.T, n *Node, keys int) RepairPlan {
	t.Helper()
	file := ExportFile{Cluster: n.Cluster(), Entries: []pb.KVUpdate{}}
	for i := 0; i < keys; i++ {
		file.Entries = append(file.Entries, pb.KVUpdate{Key: fmt.Sprintf("k%05d", i), Value: "backup", Action: pb.KVSet})
	}
	data, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	p, err := n.PreviewRestore(data, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func waitRestore(t *testing.T, n *Node, id string) RestoreJob {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		job, err := n.RestoreJobPage(id, 0, 500, "")
		if err != nil {
			t.Fatal(err)
		}
		if job.State != RestoreRunning {
			return job
		}
	}
	t.Fatal("the job did not end")
	return RestoreJob{}
}

// waitWriting returns once the job has written at least one key.
func waitWriting(t *testing.T, n *Node, id string) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if job, err := n.RestoreJobPage(id, 0, 1, ""); err != nil {
			t.Fatal(err)
		} else if job.Processed > 0 {
			return
		}
	}
	t.Fatal("the job wrote nothing")
}

func TestARestoreJobIsNotLimitedTo500Keys(t *testing.T) {
	n := newTestNode(t, transport.NewMemNet(1), "10.0.0.1:3137")
	p := previewOf(t, n, 700)
	n.Set("k00003", "concurrent", 0)
	job, err := n.StartRestore(p.ID, nil, true)
	if err != nil || job.State != RestoreRunning || job.Total != 700 {
		t.Fatalf("%+v %v", job, err)
	}
	done := waitRestore(t, n, job.ID)
	if done.State != RestoreDone || done.Restored != 699 || done.Changed != 1 || done.Processed != 700 || done.Applied || !done.Converged || done.After == nil {
		t.Fatalf("%+v", done)
	}
	if v, _ := n.Get("k00003"); v != "concurrent" {
		t.Fatalf("a concurrent write was lost: %q", v)
	}
	if v, _ := n.Get("k00699"); v != "backup" {
		t.Fatalf("the last key reads %q", v)
	}
	if done.Next != 500 || len(done.Items) != 500 || done.Matched != 700 {
		t.Fatalf("page: next %d, %d items, %d matched", done.Next, len(done.Items), done.Matched)
	}
	rest, _ := n.RestoreJobPage(job.ID, done.Next, 500, "")
	if len(rest.Items) != 200 || rest.Next != -1 || rest.Items[199].Key != "k00699" {
		t.Fatalf("last page: %d items, next %d", len(rest.Items), rest.Next)
	}
	changed, _ := n.RestoreJobPage(job.ID, 0, 10, RepairChanged)
	if changed.Matched != 1 || len(changed.Items) != 1 || changed.Items[0].Key != "k00003" {
		t.Fatalf("changed: %+v", changed.Items)
	}
}

func TestCancellingARestoreReportsWhatWasWritten(t *testing.T) {
	n := newTestNode(t, transport.NewMemNet(1), "10.0.0.1:3137")
	p := previewOf(t, n, 20000)
	job, err := n.StartRestore(p.ID, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.StartRestore(p.ID, nil, true); !errors.Is(err, ErrRestoreBusy) {
		t.Fatalf("a second job started: %v", err)
	}
	waitWriting(t, n, job.ID)
	if _, err := n.CancelRestore(job.ID); err != nil {
		t.Fatal(err)
	}
	done := waitRestore(t, n, job.ID)
	if done.State != RestoreCancelled || done.Restored == 0 || done.NotAttempted == 0 || done.Restored+done.NotAttempted != 20000 || done.Applied || done.Converged {
		t.Fatalf("%+v", done)
	}
	// The report has to match the store, key for key.
	if held := len(n.Model.Store.Updates()); held != done.Restored {
		t.Fatalf("reported %d written, the store holds %d", done.Restored, held)
	}
	skipped, _ := n.RestoreJobPage(job.ID, 0, 1, RestoreNotAttempted)
	if skipped.Matched != done.NotAttempted || skipped.Items[0].Key != fmt.Sprintf("k%05d", done.Restored) {
		t.Fatalf("%+v", skipped)
	}
	if again, err := n.CancelRestore(job.ID); err != nil || again.State != RestoreCancelled {
		t.Fatal("cancelling twice", again.State, err)
	}
	// A new preview offers exactly what is left.
	if left := previewOf(t, n, 20000); left.Total != done.NotAttempted {
		t.Fatalf("%d left to restore, want %d", left.Total, done.NotAttempted)
	}
}

func TestStoppingANodeEndsItsRestore(t *testing.T) {
	n := newTestNode(t, transport.NewMemNet(1), "10.0.0.1:3137")
	p := previewOf(t, n, 20000)
	job, err := n.StartRestore(p.ID, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	waitWriting(t, n, job.ID)
	n.Stop()
	done, err := n.RestoreJobPage(job.ID, 0, 1, "")
	if err != nil || done.State != RestoreCancelled || done.NotAttempted == 0 {
		t.Fatalf("Stop returned before the job ended: %+v %v", done, err)
	}
	if _, err := n.StartRestore(p.ID, nil, true); err == nil {
		t.Fatal("a stopped node started a restore")
	}
}

func TestStartRestoreRefusesABadSelection(t *testing.T) {
	n := newTestNode(t, transport.NewMemNet(1), "10.0.0.1:3137")
	p := previewOf(t, n, 2)
	n.Set("held", "v", 0)
	repair := n.PreviewRepair([]string{"held"}, 0, 10)
	for name, start := range map[string]func() (RestoreJob, error){
		"nothing selected": func() (RestoreJob, error) { return n.StartRestore(p.ID, nil, false) },
		"keys and all":     func() (RestoreJob, error) { return n.StartRestore(p.ID, []string{"k00000"}, true) },
		"outside the plan": func() (RestoreJob, error) { return n.StartRestore(p.ID, []string{"k00000", "other"}, false) },
		"unknown plan":     func() (RestoreJob, error) { return n.StartRestore("nope", nil, true) },
		"a repair plan":    func() (RestoreJob, error) { return n.StartRestore(repair.ID, nil, true) },
		"no differences":   func() (RestoreJob, error) { return n.StartRestore(previewOf(t, n, 0).ID, nil, true) },
	} {
		if _, err := start(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, ok := n.Get("k00000"); ok || len(n.RestoreJobs()) != 0 {
		t.Fatal("a refused job left something behind")
	}
}

func TestOnlyTheLastFewJobsAreKept(t *testing.T) {
	n := newTestNode(t, transport.NewMemNet(1), "10.0.0.1:3137")
	var ids []string
	for i := 0; i < keptRestoreJobs+1; i++ {
		n.Set("k00000", fmt.Sprint("local ", i), 0)
		job, err := n.StartRestore(previewOf(t, n, 1).ID, []string{"k00000"}, false)
		if err != nil {
			t.Fatal(err)
		}
		if done := waitRestore(t, n, job.ID); !done.Applied {
			t.Fatalf("%+v", done)
		}
		ids = append(ids, job.ID)
	}
	jobs := n.RestoreJobs()
	if len(jobs) != keptRestoreJobs || jobs[0].ID != ids[len(ids)-1] {
		t.Fatalf("kept %d jobs", len(jobs))
	}
	if _, err := n.RestoreJobPage(ids[0], 0, 1, ""); !errors.Is(err, ErrNoRestoreJob) {
		t.Fatal(err)
	}
}
