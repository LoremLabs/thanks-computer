package static

import "slices"

// PublicHashes returns the content hashes of the tenant files an HTTP request
// may name, each once, at most perStack from any one stack. The stacks take
// turns, so a caller that stops early has covered some of each. Files under a
// private root their own stack does not mark public are left out, as in
// lookupServable.
func (ix *Index) PublicHashes(perStack int) []string {
	ix.mu.Lock()
	tn := ix.tenant
	ix.mu.Unlock()

	var stacks [][]string
	for _, byStack := range tn {
		for _, tl := range byStack {
			// By path, so that two passes over one version agree on the cut.
			var rels []string
			for rel := range tl.files {
				if root := privateRoot(rel); root == "" || tl.isPublic(root) {
					rels = append(rels, rel)
				}
			}
			slices.Sort(rels)
			hashes := make([]string, 0, min(len(rels), perStack))
			for _, rel := range rels[:min(len(rels), perStack)] {
				hashes = append(hashes, tl.files[rel].hash)
			}
			if len(hashes) > 0 {
				stacks = append(stacks, hashes)
			}
		}
	}

	var out []string
	seen := map[string]bool{}
	for i := 0; len(stacks) > 0; i++ {
		stacks = slices.DeleteFunc(stacks, func(h []string) bool { return i >= len(h) })
		for _, h := range stacks {
			if !seen[h[i]] {
				seen[h[i]] = true
				out = append(out, h[i])
			}
		}
	}
	return out
}
