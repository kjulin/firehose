package guard

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kjulin/firehose/internal/core"
	"github.com/kjulin/firehose/internal/forge"
)

// Log is the guard's memory: one file per merge request in Dir, one line per
// run that finished. A log that is lost costs one run on each merge request
// and nothing else.
type Log struct{ Dir string }

// Record is one finished run.
type Record struct {
	SHA     string      `json:"sha"`          // head commit the run was for
	Input   string      `json:"input"`        // hash of the merge request when the run started
	Result  core.Result `json:"result"`       // how it ended
	Observe bool        `json:"observe"`      // the run only observed
	CI      string      `json:"ci,omitempty"` // CI result it ended with; empty if CI was still running
	At      time.Time   `json:"at"`           // when it ended
}

// ErrBusy means another process holds the log of the merge request: it is
// checking or running an iteration on it.
var ErrBusy = errors.New("another firehose run is active on this merge request")

func (l Log) path(ref forge.ChangeRef) string {
	return filepath.Join(l.Dir, fmt.Sprintf("%s_%d.jsonl", url.PathEscape(ref.Project), ref.IID))
}

// last returns the latest record for sha, nil when there is none. A line
// that cannot be read is skipped: the worst a damaged log does is one more
// run.
func (l Log) last(ref forge.ChangeRef, sha string) (*Record, error) {
	b, err := os.ReadFile(l.path(ref))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var last *Record
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var r Record
		if json.Unmarshal(sc.Bytes(), &r) == nil && r.SHA == sha {
			last = &r
		}
	}
	return last, nil
}

func (l Log) add(ref forge.ChangeRef, r Record) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(l.path(ref), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// lock takes an exclusive, non-blocking lock for the merge request.
func (l Log) lock(ref forge.ChangeRef) (unlock func(), err error) {
	if err := os.MkdirAll(l.Dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(l.path(ref)+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, ErrBusy
		}
		return nil, err
	}
	return func() { f.Close() }, nil
}
