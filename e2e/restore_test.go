package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

type restoreJob struct {
	ID           string `json:"id"`
	State        string `json:"state"`
	Total        int    `json:"total"`
	Processed    int    `json:"processed"`
	Restored     int    `json:"restored"`
	Changed      int    `json:"changed"`
	NotAttempted int    `json:"not_attempted"`
	Applied      bool   `json:"applied"`
	Matched      int    `json:"matched"`
	Next         int    `json:"next"`
	Items        []struct {
		Key    string `json:"key"`
		Status string `json:"status"`
	} `json:"items"`
}

func (n node) post(t *testing.T, path string, body interface{}, want int, into interface{}) {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	code, _, out := n.do(t, http.MethodPost, path, string(data), nil)
	if code != want {
		t.Fatalf("%s: POST %s = %d, want %d: %s", n.name, path, code, want, out)
	}
	if err := json.Unmarshal([]byte(out), into); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
}

// startRestore previews a backup of generated keys and starts a job for all of them.
func (n node) startRestore(t *testing.T, prefix string, keys int) restoreJob {
	t.Helper()
	type item struct {
		Action  string                 `json:"action"`
		Key     string                 `json:"key"`
		Value   string                 `json:"value"`
		Version map[string]interface{} `json:"version"`
	}
	items := make([]item, keys)
	for i := range items {
		items[i] = item{"set", fmt.Sprintf("%s/%05d", prefix, i), "from the backup", map[string]interface{}{"counter": 1, "node": "old"}}
	}
	var plan struct {
		ID    string `json:"id"`
		Total int    `json:"total"`
	}
	n.post(t, "/restore/preview", map[string]interface{}{
		"backup": map[string]interface{}{"cluster": "old", "entries": items}, "allow_cross_cluster": true,
	}, http.StatusOK, &plan)
	if plan.Total != keys {
		t.Fatalf("the preview has %d differences, want %d", plan.Total, keys)
	}
	var job restoreJob
	n.post(t, "/restore/jobs", map[string]interface{}{"id": plan.ID, "all": true}, http.StatusAccepted, &job)
	return job
}

func (n node) endOf(t *testing.T, id string) restoreJob {
	t.Helper()
	var job restoreJob
	eventually(t, "the restore to end", settle, func() (bool, string) {
		n.getJSON(t, "/restore/jobs/"+id+"?limit=500", &job)
		return job.State != "running", fmt.Sprintf("%d of %d", job.Processed, job.Total)
	})
	return job
}

// More keys than one request may apply, written on one node and held by all.
func TestARestoreJobReachesEveryReplica(t *testing.T) {
	job := a.endOf(t, a.startRestore(t, "restored", 600).ID)
	if job.State != "done" || job.Restored != 600 || !job.Applied {
		t.Fatalf("%+v", job)
	}
	if len(job.Items) != 500 || job.Next != 500 {
		t.Fatalf("first page has %d results, next %d", len(job.Items), job.Next)
	}
	nodes := []node{a, b, c}
	valueEverywhere(t, nodes, "restored/00000", "from the backup", converge)
	valueEverywhere(t, nodes, "restored/00599", "from the backup", converge)
	eventually(t, "every restored key on every replica", converge, func() (bool, string) {
		for _, n := range nodes {
			held := 0
			for _, e := range n.entries(t) {
				if strings.HasPrefix(e.Key, "restored/") {
					held++
				}
			}
			if held != 600 {
				return false, fmt.Sprintf("%s holds %d of 600", n.name, held)
			}
		}
		return true, ""
	})
}

// On node-damaged, which is alone in its cluster and has no limits.
func TestACancelledRestoreReportsWhatItWrote(t *testing.T) {
	job := damaged.startRestore(t, "cancelled", 20000)
	var cancelled restoreJob
	damaged.post(t, "/restore/jobs/"+job.ID+"/cancel", nil, http.StatusOK, &cancelled)
	job = damaged.endOf(t, job.ID)
	if job.State != "cancelled" || job.NotAttempted == 0 || job.Restored+job.NotAttempted != 20000 {
		t.Fatalf("%s: %d restored, %d not attempted", job.State, job.Restored, job.NotAttempted)
	}
	held := 0
	for _, e := range damaged.entries(t) {
		if strings.HasPrefix(e.Key, "cancelled/") {
			held++
		}
	}
	if held != job.Restored {
		t.Fatalf("reported %d written, node-damaged holds %d", job.Restored, held)
	}
}
