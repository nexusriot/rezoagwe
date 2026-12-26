package node

import (
	"fmt"
	"github.com/google/uuid"
	"github.com/nexusriot/rezoagwe/pkg/discovery/model"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"sort"
	"time"
	"unicode/utf8"
)

// PreviewRestore builds a stable diff without changing data. Missing local keys
// are additions; tombstones and optionally missing backup keys are deletions.
func (n *Node) PreviewRestore(data []byte, keys []string, deleteMissing, allowCrossCluster bool) (RepairPlan, error) {
	backup, err := n.readExport(data)
	if err != nil {
		return RepairPlan{}, err
	}
	if backup.Entries == nil {
		return RepairPlan{}, fmt.Errorf("backup must contain an entries array")
	}
	if backup.Cluster != n.cfg.Cluster && !allowCrossCluster {
		return RepairPlan{}, fmt.Errorf("backup cluster %q differs from %q; explicitly allow cross-cluster restore", backup.Cluster, n.cfg.Cluster)
	}
	desired := map[string]pb.KVUpdate{}
	for _, u := range backup.Entries {
		if !utf8.ValidString(u.Key) || (u.Action != pb.KVSet && u.Action != pb.KVDelete) {
			return RepairPlan{}, fmt.Errorf("invalid backup entry %q", u.Key)
		}
		if _, ok := desired[u.Key]; ok {
			return RepairPlan{}, fmt.Errorf("duplicate backup key %q", u.Key)
		}
		if u.Action == pb.KVSet && u.ExpiresAt != 0 && u.ExpiresAt <= time.Now().Unix() {
			u.Action = pb.KVDelete
			u.Value = ""
			u.ExpiresAt = 0
		}
		if u.Type != "" && u.Action == pb.KVSet {
			canonical, err := pb.NormalizeTyped(u.Type, u.Value)
			if err != nil {
				return RepairPlan{}, fmt.Errorf("invalid backup entry %q: %w", u.Key, err)
			}
			u.Value = canonical
		}
		desired[u.Key] = u
	}
	current := map[string]pb.KVUpdate{}
	for _, u := range n.Model.Store.Updates() {
		current[u.Key] = u
	}
	selected := map[string]bool{}
	for _, k := range keys {
		selected[k] = true
	}
	if deleteMissing {
		for k := range current {
			if _, ok := desired[k]; !ok {
				desired[k] = pb.KVUpdate{Key: k, Action: pb.KVDelete}
			}
		}
	}
	names := []string{}
	for k := range desired {
		if len(selected) == 0 || selected[k] {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	p := RepairPlan{ID: uuid.NewString(), Kind: "restore", From: n.Addr(), NodeID: n.Model.NodeID, CreatedAt: time.Now().Unix(), SourceCluster: backup.Cluster, SourceNode: backup.Node, Items: []RepairCandidate{}}
	for _, k := range names {
		d := desired[k]
		c, exists := current[k]
		if exists && c.Action == d.Action && (d.Action == pb.KVDelete || (c.Type == d.Type && n.sameValue(c, d) && c.ExpiresAt == d.ExpiresAt)) {
			continue
		}
		item := RepairCandidate{Key: k, Desired: &d, Change: "add"}
		if exists {
			copy := c
			item.Current = &copy
			item.Change = "overwrite"
		}
		if d.Action == pb.KVDelete {
			item.Change = "delete"
		}
		p.Items = append(p.Items, item)
	}
	p.Total = len(p.Items)
	return n.cachePlan(p, 0, 100), nil
}

// sameValue compares what a reader sees: the same private value is never encrypted
// the same way twice, and an older backup may have it in plain.
func (n *Node) sameValue(a, b pb.KVUpdate) bool {
	if a.Value == b.Value {
		return true
	}
	if a.Type != "" {
		return false
	}
	x, xs := n.Model.Store.Reveal(a.Key, "", a.Value)
	y, ys := n.Model.Store.Reveal(b.Key, "", b.Value)
	return xs != model.PrivateLocked && ys != model.PrivateLocked && x == y
}

// ApplyRestore applies up to 500 selected keys and returns when they are done.
// StartRestore has no such limit.
func (n *Node) ApplyRestore(id string, keys []string) (RepairReport, error) {
	if len(keys) == 0 || len(keys) > 500 {
		return RepairReport{}, fmt.Errorf("select 1–500 keys")
	}
	if err := n.Members.CheckWrite(); err != nil {
		return RepairReport{}, err
	}
	p, err := n.restorePlan(id)
	if err != nil {
		return RepairReport{}, err
	}
	if p.Items, err = selectItems(p.Items, keys); err != nil {
		return RepairReport{}, err
	}
	p.Total = len(p.Items)
	p.Next = -1
	return n.ApplyRepairPlan(p), nil
}

func (n *Node) restorePlan(id string) (RepairPlan, error) {
	n.repairMu.Lock()
	p, ok := n.repairPlans[id]
	n.repairMu.Unlock()
	if !ok || p.Kind != "restore" || time.Now().Unix()-p.CreatedAt > 600 {
		return RepairPlan{}, fmt.Errorf("restore preview expired; preview again")
	}
	return p, nil
}

func selectItems(items []RepairCandidate, keys []string) ([]RepairCandidate, error) {
	wanted := make(map[string]bool, len(keys))
	for _, k := range keys {
		wanted[k] = true
	}
	chosen := make([]RepairCandidate, 0, len(wanted))
	for _, item := range items {
		if wanted[item.Key] {
			chosen = append(chosen, item)
			delete(wanted, item.Key)
		}
	}
	if len(wanted) > 0 {
		return nil, fmt.Errorf("selected key is not in this preview")
	}
	return chosen, nil
}
