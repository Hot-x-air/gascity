package acceptancehelpers

import "strings"

// RecordedScopeCallsUnder returns the recorded bd forks whose BEADS_DIR or
// working directory is root or a path under it.
//
// A record is one line starting with ts=. Continuation lines are ignored:
// an older shim wrote argv with its newlines intact, so a city-store
// `bd create` whose description named a rig path split into several lines
// and a substring match counted each of those lines as a touch of the rig.
// Matching beads_dir and pwd, not argv, is what makes a city-store write
// that mentions the rig stay a city call.
func RecordedScopeCallsUnder(log, root string) []string {
	if root == "" {
		return nil
	}
	var hits []string
	for _, line := range strings.Split(log, "\n") {
		if !strings.HasPrefix(line, "ts=") {
			continue
		}
		beadsDir, pwd, ok := parseScopeRecord(line)
		if !ok {
			continue
		}
		if pathIsUnder(beadsDir, root) || pathIsUnder(pwd, root) {
			hits = append(hits, line)
		}
	}
	return hits
}

func parseScopeRecord(line string) (beadsDir, pwd string, ok bool) {
	const (
		beadsKey = " beads_dir="
		pwdKey   = " pwd="
		argvKey  = " argv="
	)
	i := strings.Index(line, beadsKey)
	j := strings.Index(line, pwdKey)
	k := strings.Index(line, argvKey)
	if i < 0 || j < 0 || k < 0 || i >= j || j >= k {
		return "", "", false
	}
	return line[i+len(beadsKey) : j], line[j+len(pwdKey) : k], true
}

func pathIsUnder(path, root string) bool {
	if path == "" || root == "" {
		return false
	}
	if path == root {
		return true
	}
	if !strings.HasSuffix(root, "/") {
		root += "/"
	}
	return strings.HasPrefix(path, root)
}
