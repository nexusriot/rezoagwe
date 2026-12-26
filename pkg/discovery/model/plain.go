package model

import (
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/nexusriot/rezoagwe/pkg/vault"
)

// outdated reports whether part of what was loaded is not encrypted the way it
// would be now.
func (p *Persister) outdated() bool {
	return p.rewrite || (p.disk != nil && p.disk.outdated())
}

func (d *diskLog) outdated() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	for seg := range d.files {
		if !d.vault.Current(d.keys[seg]) {
			return true
		}
	}
	return false
}

// PlainLeftovers returns the files a node with its state at path no longer uses
// and that anybody can still read: copies set aside because they were damaged or
// in another format, and the original of a state that moved into a profile.
// Nothing removes them on its own, since they may be the only copy of something.
func PlainLeftovers(path string) []string {
	var found []string
	add := func(name string) {
		if PlainFile(name) {
			found = append(found, name)
		}
	}
	for _, base := range []string{path, path + ".wal", path + ".members", diskDirOf(path)} {
		for _, why := range []string{"corrupt", "migrated", "retired", "damaged"} {
			names, _ := filepath.Glob(globEscape(base) + "." + why + "-*")
			for _, name := range names {
				if info, err := os.Stat(name); err == nil && info.IsDir() {
					if segs, _ := listSegments(name); len(segs) > 0 && PlainFile(segmentPath(name, segs[0])) {
						found = append(found, name)
					}
					continue
				}
				add(name)
			}
		}
	}
	if profiles := filepath.Dir(filepath.Dir(path)); filepath.Base(profiles) == "profiles" {
		legacy := filepath.Join(filepath.Dir(profiles), filepath.Base(path))
		add(legacy)
		add(legacy + ".wal")
	}
	sort.Strings(found)
	return found
}

func globEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, "*", `\*`, "?", `\?`, "[", `\[`).Replace(s)
}

// PlainFile reports whether name is a file with something in it that is not
// encrypted, be it as a whole or line by line.
func PlainFile(name string) bool {
	f, err := os.Open(name)
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, 12)
	n, _ := f.Read(head)
	head = head[:n]
	return n > 0 && !vault.Sealed(head) && !strings.HasPrefix(string(head), "UlpHV0VOQz") // magic, in base64
}
