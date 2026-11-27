// Package diff describes a change as a list of files with line counts. It is
// computed from git, never from the forge API (which truncates large diffs).
package diff

// File is one changed path.
type File struct {
	Path    string // new path (old path for deletions)
	OldPath string // set for renames
	Status  string // A | M | D | R
	Added   int
	Deleted int
	Binary  bool
}

type Diff struct {
	Files []File
}

func (d Diff) Paths() []string {
	out := make([]string, 0, len(d.Files))
	for _, f := range d.Files {
		out = append(out, f.Path)
		if f.OldPath != "" && f.OldPath != f.Path {
			out = append(out, f.OldPath)
		}
	}
	return out
}

func (d Diff) LinesAdded() (n int) {
	for _, f := range d.Files {
		n += f.Added
	}
	return
}

func (d Diff) LinesDeleted() (n int) {
	for _, f := range d.Files {
		n += f.Deleted
	}
	return
}
