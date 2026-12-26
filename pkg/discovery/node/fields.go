package node

import (
	"errors"
	"fmt"
	"slices"

	"github.com/nexusriot/rezoagwe/pkg/discovery/model"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

// ErrNoMaps means that a peer would refuse a map.
var ErrNoMaps = errors.New("a peer's version has no maps yet, so it would never hold this one")

// SetField gives one field of a map a value, creating the map empty. Fields set
// elsewhere at the same time stay; of two values for the same field one wins.
func (n *Node) SetField(key, name, value string) (model.Entry, error) {
	if peers := n.withoutMaps(); len(peers) > 0 {
		return model.Entry{}, fmt.Errorf("%w: update %s first", ErrNoMaps, n.peerName(peers[0]))
	}
	return n.typed(n.Model.Store.SetField(key, name, value))
}

// RemoveField removes one field. Removing one that is not there is not an error.
func (n *Node) RemoveField(key, name string) (model.Entry, error) {
	u, err := n.Model.Store.RemoveField(key, name)
	if err == nil && u.Key == "" && u.Version.Zero() {
		e, _ := n.Model.Store.GetEntry(key)
		return e, nil
	}
	return n.typed(u, err)
}

// withoutMaps lists the peers that said what they can do and did not name maps.
func (n *Node) withoutMaps() (out []string) {
	for _, p := range n.Model.GetNodes() {
		if known, can := n.peerCan(p, pb.CapMaps); known && !can {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}
