package core

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/kjulin/firehose/internal/workspace"
)

// The stages of an iteration do not hand results to each other. Each stage
// writes what it concluded as a file into the work directory of the run, and
// reads what it needs from the files of the stages before it. The agents read
// the same files. So the directory shows how far a run got and what every
// stage made of it, and the state firehose keeps on the merge request is
// these files, stored at the end of a run and restored at the start.
//
// Nothing but firehose may write there, but that is not enforced: the
// steward's sandbox can write the run directory, work/ included. So firehose
// does not take the files on trust. It notes a checksum of every file it writes and
// checks it whenever it reads one back, and before every agent it checks the
// whole directory. A file that changed, vanished or appeared stops the run.

// The files of the work directory, by the stage that writes them.
const (
	fileMR       = "mr.json"                 // open, refreshed after CI and before approving: the merge request
	fileComments = "comments.json"           // open, refreshed with it: the comment history
	fileDiff     = "diff.patch"              // open: base..head
	fileHistory  = "history.json"            // open: what firehose recorded on earlier runs
	fileClassify = "classify.json"           // classify: the tier and why
	filePolicy   = "policy.json"             // classify: what the policy allows on this merge request
	fileSince    = "since-last-review.patch" // review: what changed since the commit reviewed last
	fileReview   = "review.json"             // review: summary and findings
	fileCI       = "ci.json"                 // ci: state and failed jobs
	fileSteward  = "steward.json"            // steward: its move and its account of it
	fileApprover = "approver.json"           // approver: its verdict and reasons
	fileSpend    = "spend.json"              // every agent call: what this commit has cost
)

type workdir struct {
	run  *workspace.Run
	sums map[string][sha256.Size]byte
	// stray is told the name of each entry that verify removed.
	stray func(name string)
}

func newWorkdir(run *workspace.Run) *workdir {
	return &workdir{run: run, sums: map[string][sha256.Size]byte{}}
}

// put writes a file: a string or bytes as they are, anything else as JSON.
func (w *workdir) put(name string, v any) error {
	var data []byte
	switch t := v.(type) {
	case []byte:
		data = t
	case string:
		data = []byte(t)
	default:
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false) // agents read these files; "<" is easier on them than "<"
		enc.SetIndent("", "  ")
		if err := enc.Encode(v); err != nil {
			return fmt.Errorf("work/%s: %w", name, err)
		}
		data = buf.Bytes()
	}
	if err := w.run.WriteWork(name, data); err != nil {
		return err
	}
	w.sums[name] = sha256.Sum256(data)
	return nil
}

// raw returns a file as it was written. ok is false when no stage has
// written it. A file that is not what firehose wrote is an error.
func (w *workdir) raw(name string) (data []byte, ok bool, err error) {
	want, ok := w.sums[name]
	if !ok {
		return nil, false, nil
	}
	data, err = os.ReadFile(filepath.Join(w.run.Work, name))
	if err != nil {
		return nil, false, fmt.Errorf("work/%s was written by firehose and cannot be read back: %w", name, err)
	}
	if sha256.Sum256(data) != want {
		return nil, false, fmt.Errorf("work/%s was changed after firehose wrote it; refusing to go on", name)
	}
	return data, true, nil
}

// get decodes a JSON file into v. ok is false when no stage has written it.
func (w *workdir) get(name string, v any) (ok bool, err error) {
	data, ok, err := w.raw(name)
	if err != nil || !ok {
		return false, err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return false, fmt.Errorf("work/%s: %w", name, err)
	}
	return true, nil
}

// must is get for a file an earlier stage always writes.
func (w *workdir) must(name string, v any) error {
	ok, err := w.get(name, v)
	if err == nil && !ok {
		err = fmt.Errorf("work/%s is missing: the stage that writes it has not run", name)
	}
	return err
}

func (w *workdir) has(name string) bool {
	_, ok := w.sums[name]
	return ok
}

// drop removes a file, for a stage that takes back what it wrote.
func (w *workdir) drop(name string) error {
	delete(w.sums, name)
	if err := os.Remove(filepath.Join(w.run.Work, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// names lists the files, sorted.
func (w *workdir) names() []string {
	names := make([]string, 0, len(w.sums))
	for n := range w.sums {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// verify checks that the directory holds exactly what firehose wrote.
func (w *workdir) verify() error {
	if fi, err := os.Lstat(w.run.Work); err != nil {
		return fmt.Errorf("work/ cannot be read: %w", err)
	} else if !fi.IsDir() {
		return errors.New("work/ was replaced by something that is not a directory; refusing to go on")
	}
	entries, err := os.ReadDir(w.run.Work)
	if err != nil {
		return fmt.Errorf("work/ cannot be read: %w", err)
	}
	// An entry firehose did not write is removed, so that neither firehose
	// nor a later agent can take it for a result. It is not a reason to stop:
	// a tool the steward runs may leave its own files where the shell stood.
	for _, e := range entries {
		if _, ok := w.sums[e.Name()]; ok {
			continue
		}
		if err := os.RemoveAll(filepath.Join(w.run.Work, e.Name())); err != nil {
			return fmt.Errorf("work/%s was not written by firehose and cannot be removed: %w", e.Name(), err)
		}
		if w.stray != nil {
			w.stray(e.Name())
		}
	}
	for _, name := range w.names() {
		if _, _, err := w.raw(name); err != nil {
			return err
		}
	}
	return nil
}
