package github

// statusCheckNewerMatrix returns, for the entries at members, whether entry a
// is provably newer than entry b as newer[a][b].
func statusCheckNewerMatrix(checks []statusCheckRun, members []int) [][]bool {
	newer := make([][]bool, len(members))
	for a := range members {
		newer[a] = make([]bool, len(members))
		for b := range members {
			newer[a][b] = a != b && checks[members[a]].newerThan(checks[members[b]])
		}
	}
	return newer
}

// statusCheckOrderContradicts reports whether the pairwise order has a cycle.
// newerThan picks job ids or start times pair by pair, and two
// criteria need not agree across three entries, so A can be newer than B, B
// than C and C than A. Even if a fourth entry is newer than all three,
// contradictory evidence prevents safely reducing the group, so the caller
// keeps every entry.
func statusCheckOrderContradicts(newer [][]bool) bool {
	reach := make([][]bool, len(newer))
	for a := range newer {
		reach[a] = append([]bool(nil), newer[a]...)
	}
	for via := range reach {
		for from := range reach {
			if !reach[from][via] {
				continue
			}
			for to := range reach {
				if reach[via][to] {
					reach[from][to] = true
				}
			}
		}
	}
	for a := range reach {
		if reach[a][a] {
			return true
		}
	}
	return false
}
