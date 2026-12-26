package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/client"
	"github.com/nexusriot/rezoagwe/pkg/discovery/node"
)

// largestApply is how many keys the gateway applies within one request. More
// than that runs as a job.
const largestApply = 500

func (c *command) restore() (int, error) {
	switch {
	case c.listJobs:
		jobs, err := c.client.RestoreJobs()
		if err != nil {
			return exitError, err
		}
		return exitOK, writeJSON(jobs)
	case c.jobID != "":
		return c.restoreJob()
	case c.cancel || c.results != "" || c.status != "":
		return exitError, fmt.Errorf("-cancel, -results and -status need -job ID")
	case c.preview:
		return c.previewRestore()
	case c.planID == "" || (len(c.args) == 0) == !c.all:
		return exitError, fmt.Errorf("restore requires -preview FILE, or -plan ID with either explicit keys or -all")
	case c.all || len(c.args) > largestApply || c.detach:
		return c.startRestore()
	}
	report, err := c.client.ApplyRestore(c.planID, c.args)
	if err != nil {
		return codeFor(err), err
	}
	if err = writeJSON(report); err != nil {
		return exitError, err
	}
	if !report.Complete {
		return exitDivergent, nil
	}
	return exitOK, nil
}

func (c *command) previewRestore() (int, error) {
	if c.planID != "" {
		p, err := c.client.RepairPlanPage(c.planID, c.offset, c.limit)
		if err != nil {
			return codeFor(err), err
		}
		return exitOK, writeJSON(p)
	}
	if len(c.args) != 1 {
		return exitError, fmt.Errorf("restore -preview requires a backup file")
	}
	data, err := os.ReadFile(c.args[0])
	if err == nil {
		data, err = c.openExport(data)
	}
	if err != nil {
		return exitError, err
	}
	p, err := c.client.PreviewRestore(data, c.deleteMissing, c.crossCluster)
	if err != nil {
		return codeFor(err), err
	}
	return exitOK, writeJSON(p)
}

func (c *command) startRestore() (int, error) {
	job, err := c.client.StartRestore(c.planID, c.args, c.all)
	if err != nil {
		return exitError, err
	}
	if c.detach {
		return exitOK, writeJSON(job)
	}
	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(interrupt)
	job, err = followRestore(c.client, job, interrupt, os.Stderr, 250*time.Millisecond)
	if err != nil {
		return exitError, err
	}
	if err := writeJSON(job); err != nil {
		return exitError, err
	}
	return restoreCode(job), nil
}

func restoreCode(job node.RestoreJob) int {
	if job.State == node.RestoreRunning || (job.Applied && job.Converged) {
		return exitOK
	}
	return exitDivergent
}

// followRestore prints progress until the job ends. An interrupt cancels the
// job and goes on following, so the caller still learns what was written.
func followRestore(c *client.Client, job node.RestoreJob, interrupt <-chan os.Signal, progress io.Writer, every time.Duration) (node.RestoreJob, error) {
	fmt.Fprintf(progress, "restore job %s: %d keys\n", job.ID, job.Total)
	last, failures, cancelling := "", 0, false
	for job.State == node.RestoreRunning {
		wait := time.NewTimer(every)
		select {
		case <-interrupt:
			wait.Stop()
			if cancelling {
				return job, fmt.Errorf("stopped waiting; see how it ended with: restore -job %s", job.ID)
			}
			cancelling = true
			fmt.Fprintln(progress, "cancelling; keys already written stay")
			if _, err := c.CancelRestore(job.ID); err != nil {
				return job, fmt.Errorf("the job was not cancelled and is still running (%w); try: restore -job %s -cancel", err, job.ID)
			}
			continue
		case <-wait.C:
		}
		next, err := c.RestoreJob(job.ID, 0, 1, "")
		if err != nil {
			// The job is on the node and does not depend on this connection.
			if failures++; failures < 5 && client.Status(err) == 0 {
				continue
			}
			return job, fmt.Errorf("lost sight of the job, which may still be running (%w); see restore -job %s", err, job.ID)
		}
		failures, job = 0, next
		line := fmt.Sprintf("%d/%d", job.Processed, job.Total)
		if job.Phase == node.RestoreComparing {
			line += ", comparing replicas"
		}
		if line != last {
			fmt.Fprintln(progress, line)
			last = line
		}
	}
	// The per-key list can be long; -job pages it and -results saves it.
	job.Items, job.Next = []node.RepairOutcome{}, -1
	return job, nil
}

func (c *command) restoreJob() (int, error) {
	if c.cancel {
		job, err := c.client.CancelRestore(c.jobID)
		if err != nil {
			return exitError, err
		}
		return exitOK, writeJSON(job)
	}
	status := node.RepairStatus(c.status)
	if c.results != "" {
		job, err := allResults(c.client, c.jobID, status)
		if err != nil {
			return exitError, err
		}
		data, err := json.MarshalIndent(job, "", "  ")
		if err != nil {
			return exitError, err
		}
		// Key names can be sensitive too, so the file is private.
		if err := writeFileAtomic(c.results, append(data, '\n'), 0o600); err != nil {
			return exitError, fmt.Errorf("write results to %s: %w", c.results, err)
		}
		fmt.Printf("%d results written to %s\n", len(job.Items), c.results)
		return restoreCode(job), nil
	}
	job, err := c.client.RestoreJob(c.jobID, c.offset, c.limit, status)
	if err != nil {
		return exitError, err
	}
	if err := writeJSON(job); err != nil {
		return exitError, err
	}
	return restoreCode(job), nil
}

// allResults gathers every page. A running job's results are still changing, so
// saving them would mix states from different moments.
func allResults(c *client.Client, id string, status node.RepairStatus) (node.RestoreJob, error) {
	job, err := c.RestoreJob(id, 0, 500, status)
	if err != nil {
		return job, err
	}
	if job.State == node.RestoreRunning {
		return job, fmt.Errorf("the job is still running (%d/%d); save its results once it ends", job.Processed, job.Total)
	}
	for next := job.Next; next >= 0; {
		page, err := c.RestoreJob(id, next, 500, status)
		if err != nil {
			return job, err
		}
		job.Items = append(job.Items, page.Items...)
		next = page.Next
	}
	job.Next = -1
	return job, nil
}
