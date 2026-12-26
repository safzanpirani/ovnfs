package checkout

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"github.com/stencil-hq/ovnfs/api"
	"github.com/stencil-hq/ovnfs/internal/hostfile"
)

// renameAliases pairs additions and deletions that the folder resolves to
// one directory entry. Applying them independently can skip the addition
// (the file is already there) and then remove the only copy.
func renameAliases(root string, changes []api.Change) (map[string]string, error) {
	var added, deleted bool
	for _, c := range changes {
		added = added || c.Status == "A"
		deleted = deleted || c.Status == "D"
	}
	if !added || !deleted {
		return nil, nil
	}
	fold := cases.Fold()
	key := func(p string) string { return fold.String(norm.NFD.String(p)) }
	removed := make(map[string]string)
	for _, c := range changes {
		if c.Status == "D" {
			removed[key(c.Path)] = c.Path
		}
	}
	aliases := make(map[string]string)
	for _, c := range changes {
		if c.Status != "A" {
			continue
		}
		old := removed[key(c.Path)]
		if old == "" {
			continue
		}
		a, b := filepath.Join(root, filepath.FromSlash(old)), filepath.Join(root, filepath.FromSlash(c.Path))
		before, err := hostfile.Lstat(a)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		after, err := hostfile.Lstat(b)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !os.SameFile(before, after) {
			continue
		}
		// Two hard links can have the same inode but distinct names.
		entries, err := os.ReadDir(filepath.Dir(a))
		if err != nil {
			return nil, err
		}
		var haveOld, haveNew bool
		for _, e := range entries {
			haveOld = haveOld || e.Name() == filepath.Base(a)
			haveNew = haveNew || e.Name() == filepath.Base(b)
		}
		if haveOld && haveNew && filepath.Base(a) != filepath.Base(b) {
			continue
		}
		aliases[old], aliases[c.Path] = c.Path, old
	}
	return aliases, nil
}
