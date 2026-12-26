package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/client"
	"github.com/nexusriot/rezoagwe/pkg/discovery/httpapi"
	"github.com/nexusriot/rezoagwe/pkg/discovery/node"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/transport"
)

func restoreSetup(t *testing.T, keys int) (*client.Client, string) {
	t.Helper()
	n, err := node.New(node.Config{NodeAddr: "10.0.0.1:3137", Transport: transport.NewMemNet(1).Node("10.0.0.1:3137")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	n.Start()
	t.Cleanup(n.Stop)
	srv, err := httpapi.Serve(httpapi.Config{Addr: "127.0.0.1:0"}, n)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	file := node.ExportFile{Cluster: n.Cluster()}
	for i := 0; i < keys; i++ {
		file.Entries = append(file.Entries, pb.KVUpdate{Key: fmt.Sprintf("k%05d", i), Value: "s3cret", Action: pb.KVSet})
	}
	data, _ := json.Marshal(file)
	c := client.New(client.Config{BaseURL: srv.URL()})
	p, err := c.PreviewRestore(data, false, false)
	if err != nil || p.Total != keys {
		t.Fatal(p.Total, err)
	}
	return c, p.ID
}

func TestFollowingARestoreToItsEnd(t *testing.T) {
	c, plan := restoreSetup(t, 700)
	job, err := c.StartRestore(plan, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	var progress bytes.Buffer
	job, err = followRestore(c, job, nil, &progress, time.Millisecond)
	if err != nil || job.Restored != 700 || restoreCode(job) != exitOK {
		t.Fatalf("%+v %v", job, err)
	}
	if !strings.Contains(progress.String(), "700/700") {
		t.Fatalf("progress:\n%s", progress.String())
	}

	path := filepath.Join(t.TempDir(), "results.json")
	if code, err := (&command{client: c, jobID: job.ID, results: path}).restore(); err != nil || code != exitOK {
		t.Fatal(code, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved node.RestoreJob
	if err := json.Unmarshal(data, &saved); err != nil || len(saved.Items) != 700 || saved.Items[699].Key != "k00699" {
		t.Fatalf("saved %d results, %v", len(saved.Items), err)
	}
	if bytes.Contains(data, []byte("s3cret")) {
		t.Fatal("the results file holds values")
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatal(info.Mode())
	}
}

func TestInterruptingARestoreCancelsTheJob(t *testing.T) {
	c, plan := restoreSetup(t, 20000)
	job, err := c.StartRestore(plan, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := allResults(c, job.ID, ""); err == nil {
		t.Fatal("saved the results of a running job")
	}
	interrupt := make(chan os.Signal, 1)
	interrupt <- os.Interrupt
	var progress bytes.Buffer
	job, err = followRestore(c, job, interrupt, &progress, time.Millisecond)
	if err != nil || job.State != node.RestoreCancelled || job.NotAttempted == 0 || restoreCode(job) != exitDivergent {
		t.Fatalf("%+v %v", job, err)
	}
}

func TestRestoreArguments(t *testing.T) {
	c, plan := restoreSetup(t, 1)
	for name, cmd := range map[string]*command{
		"no keys":             {planID: plan},
		"keys and -all":       {planID: plan, all: true, args: []string{"k00000"}},
		"-all without a plan": {all: true},
		"-cancel alone":       {cancel: true},
		"an unknown job":      {jobID: "nope"},
		"an unknown status":   {jobID: "nope", status: "failed"},
	} {
		cmd.client = c
		if code, err := cmd.restore(); err == nil || code != exitError {
			t.Errorf("%s: %d, %v", name, code, err)
		}
	}
	if jobs, err := c.RestoreJobs(); err != nil || len(jobs) != 0 {
		t.Fatal(jobs, err)
	}
}
